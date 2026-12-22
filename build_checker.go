// composeRunner runs `docker compose ...` invocations.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// composeRunner runs `docker compose ...` invocations. It is an interface so
// build-mode tests can drive the rebuild/recreate decision without a real
// Docker daemon or compose CLI. The real implementation shells out to the
// `docker compose` plugin.
type composeRunner interface {
	// Build runs `docker compose <target> build --pull <service>`.
	Build(ctx context.Context, t composeTarget) error
	// Up runs `docker compose <target> up -d <service>`.
	Up(ctx context.Context, t composeTarget) error
	// UpNoDeps runs `docker compose <target> up -d --no-deps <service>`.
	UpNoDeps(ctx context.Context, t composeTarget) error
	// UpNoDepsNoPull is UpNoDeps with `--pull never`, which overrides the file's pull_policy.
	UpNoDepsNoPull(ctx context.Context, t composeTarget) error
	// ConfigHash runs `docker compose <target> config --hash <service>`.
	ConfigHash(ctx context.Context, t composeTarget) (string, error)
	// CreateRequest returns the container create request `docker compose <target> up` would send for the service now.
	CreateRequest(ctx context.Context, t composeTarget) ([]byte, error)
}

// composeTarget is the service a compose invocation acts on, addressed
// exactly as the running container reports itself.
type composeTarget struct {
	ConfigFiles []string // com.docker.compose.project.config_files
	WorkingDir  string   // com.docker.compose.project.working_dir
	Project     string   // com.docker.compose.project
	Service     string   // com.docker.compose.service
}

// composeTargetFor builds the target for a container's own compose service.
func composeTargetFor(info ContainerInfo) composeTarget {
	return composeTarget{
		ConfigFiles: splitConfigFiles(info.ComposeConfigFiles),
		WorkingDir:  info.ComposeWorkingDir,
		Project:     info.ComposeProject,
		Service:     info.ComposeService,
	}
}

// execComposeRunner is the production composeRunner: it execs the docker CLI.
type execComposeRunner struct{}

func (execComposeRunner) Build(ctx context.Context, t composeTarget) error {
	return t.run(ctx, "build", "--pull", t.Service)
}

func (execComposeRunner) Up(ctx context.Context, t composeTarget) error {
	return t.run(ctx, "up", "-d", t.Service)
}

func (execComposeRunner) UpNoDeps(ctx context.Context, t composeTarget) error {
	return t.run(ctx, "up", "-d", "--no-deps", t.Service)
}

func (execComposeRunner) UpNoDepsNoPull(ctx context.Context, t composeTarget) error {
	return t.run(ctx, "up", "-d", "--no-deps", "--pull", "never", t.Service)
}

// run pre-flights the compose files, then execs `docker compose <args>`.
func (t composeTarget) run(ctx context.Context, args ...string) error {
	if err := checkComposeFilesVisible(t.ConfigFiles); err != nil {
		return err
	}
	return runDockerCompose(ctx, composeArgs(t, args...))
}

// checkComposeFilesVisible verifies every compose file is readable by THIS
// process before the docker CLI is exec'd. The paths come from the container's
// com.docker.compose.project.config_files label and are HOST paths. A
// containerized docker-updater sees them only if the compose tree is
// bind-mounted at the identical path. Without this the operator gets compose's
// bare "no such file or directory" with no hint that the file exists and the
// mount is what is missing.
func checkComposeFilesVisible(configFiles []string) error {
	for _, f := range configFiles {
		if _, err := os.Stat(f); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				dir := filepath.Dir(f)
				return fmt.Errorf("compose file %s is not visible to docker-updater: it comes from the container's "+
					"com.docker.compose.project.config_files label and must be reachable at that exact path here "+
					"(mount it, e.g. -v %s:%s:ro)", f, dir, dir)
			}
			return fmt.Errorf("compose file %s: %w", f, err)
		}
	}
	return nil
}

// composeArgs assembles the `compose` argument list shared by Build and Up.
func composeArgs(t composeTarget, rest ...string) []string {
	args := []string{"compose"}
	for _, f := range t.ConfigFiles {
		if f != "" {
			args = append(args, "-f", f)
		}
	}
	if t.WorkingDir != "" {
		args = append(args, "--project-directory", t.WorkingDir)
	}
	if t.Project != "" {
		args = append(args, "-p", t.Project)
	}
	return append(args, rest...)
}

// composeLogWriter is where a child compose process's combined output is streamed.
var composeLogWriter io.Writer = os.Stderr

// Bounds for the output tail attached to a failed compose invocation's error:
// the last composeErrTailLines lines.
const (
	composeErrTailLines = 20
	composeErrTailBytes = 2048
)

func runDockerCompose(ctx context.Context, args []string) error {
	return runLoggedCommand(ctx, "docker", args)
}

// runLoggedCommand runs name with args, streaming the child's combined output
// to the updater's own log while retaining a bounded tail. On a non-zero exit
// the tail is folded into the returned error. The dashboard and webhooks name
// the actual cause instead of a bare "exit status 1".
func runLoggedCommand(ctx context.Context, name string, args []string) error {
	cmd := exec.CommandContext(ctx, name, args...)

	// Stdout and Stderr share the writer value, so os/exec serializes writes to it (no interleaving corruption).
	tail := &tailBuffer{max: composeErrTailBytes}
	out := io.MultiWriter(composeLogWriter, tail)
	cmd.Stdout = out
	cmd.Stderr = out

	if err := cmd.Run(); err != nil {
		// A bare *exec.ExitError renders as "exit status 1", which names no cause
		// at all.
		if t := tail.tail(composeErrTailLines); t != "" {
			return fmt.Errorf("%s %s: %w; last output:\n%s", name, strings.Join(args, " "), err, t)
		}
		return fmt.Errorf("%s %s: %w (no output)", name, strings.Join(args, " "), err)
	}
	return nil
}

// tailBuffer is an io.Writer retaining only the last max bytes written.
type tailBuffer struct {
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

// tail returns the retained output trimmed to at most maxLines final lines,
// with leading/trailing whitespace dropped. Empty when the command wrote
// nothing.
func (t *tailBuffer) tail(maxLines int) string {
	s := strings.TrimSpace(string(t.buf))
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\r")
	}
	return strings.Join(lines, "\n")
}

// defaultComposeRunner is the runner used in production. Var so tests can substitute a fake.
var defaultComposeRunner composeRunner = execComposeRunner{}

// baseDigestStore records, per build-mode service, the base image identity
// last observed or built from.
var baseDigestStore = struct {
	sync.Mutex
	digests map[string]string
}{digests: make(map[string]string)}

// prefixIncapableStore records build-mode services whose Dockerfile can never
// satisfy the layer-prefix check.
var prefixIncapableStore = struct {
	sync.Mutex
	keys map[string]bool
}{keys: make(map[string]bool)}

// buildStateKey identifies a build-mode service across container recreations.
func buildStateKey(info ContainerInfo) string {
	if info.ComposeProject != "" && info.ComposeService != "" {
		return info.ComposeProject + "/" + info.ComposeService + ":" + info.BaseImage
	}
	return info.ID + ":" + info.BaseImage
}

func isPrefixIncapable(key string) bool {
	prefixIncapableStore.Lock()
	defer prefixIncapableStore.Unlock()
	return prefixIncapableStore.keys[key]
}

// markPrefixIncapable switches a service to base-digest change tracking,
// logging the fallback once.
func markPrefixIncapable(info ContainerInfo) {
	key := buildStateKey(info)
	prefixIncapableStore.Lock()
	already := prefixIncapableStore.keys[key]
	prefixIncapableStore.keys[key] = true
	prefixIncapableStore.Unlock()
	if !already {
		log.Printf("container %s: rebuilt image does not extend base %s (final stage is not built directly FROM it); falling back to base-digest change tracking", info.Name, info.BaseImage)
	}
}

// resolveBaseImage determines the registry image build mode should watch.
// Preference: the explicit docker-updater.base-image label, else the FROM of
// the service's build (inline dockerfile_inline or a Dockerfile under the
// compose working dir). Returns "" if neither resolves.
//
// readFile is injected so tests don't touch the filesystem.
func resolveBaseImage(info ContainerInfo, readFile func(string) (string, error)) string {
	if explicit := strings.TrimSpace(info.Labels["docker-updater.base-image"]); explicit != "" {
		return explicit
	}

	// Inline Dockerfile via the compose `build.dockerfile_inline` field is
	// surfaced by compose as a label on the container's image config in some
	// setups.
	if inline := info.Labels["docker-updater.dockerfile-inline"]; inline != "" {
		if base := parseBaseImageFromDockerfile(inline); base != "" && isRegistryBase(base) {
			return base
		}
	}

	// Otherwise look for a Dockerfile in the compose working dir (or alongside
	// the first config file).
	for _, dir := range candidateBuildDirs(info) {
		path := filepath.Join(dir, "Dockerfile")
		content, err := readFile(path)
		if err != nil {
			continue
		}
		if base := parseBaseImageFromDockerfile(content); base != "" && isRegistryBase(base) {
			return base
		}
	}

	return ""
}

// isRegistryBase reports whether a parsed FROM base is a watchable registry
// image, as opposed to `scratch`. Otherwise, a build-local stage alias that
// failed to resolve.
func isRegistryBase(base string) bool {
	if base == "" || strings.EqualFold(base, "scratch") {
		return false
	}
	// A base referencing a build ARG (e.g. ${BASE} or $BASE) cannot be
	// resolved statically; skip rather than guess.
	if strings.Contains(base, "$") {
		return false
	}
	return hasRepository(base)
}

// candidateBuildDirs returns directories to look for a Dockerfile in,
// preferring the compose working dir, then the directory of each config file.
func candidateBuildDirs(info ContainerInfo) []string {
	var dirs []string
	if info.ComposeWorkingDir != "" {
		dirs = append(dirs, info.ComposeWorkingDir)
	}
	for _, f := range splitConfigFiles(info.ComposeConfigFiles) {
		dirs = append(dirs, filepath.Dir(f))
	}
	return dirs
}

// splitConfigFiles splits the comma-separated compose config_files label into
// individual file paths.
func splitConfigFiles(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readFileString reads a file's full contents as a string for resolveBaseImage.
func readDockerfile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// checkBuildUpdate reports whether a build-mode container's derived image is stale relative to its base image. It pulls ONLY the base image (never the local derived tag), then determines staleness from ground truth. An image built FROM a base starts with exactly the base's RootFS layers. The base being a layer prefix of the derived image means the derived image extends the CURRENT base. This needs no persisted state -- it survives updater restarts and detects staleness that predates this process (the failure mode of the first-seen-digest baseline, which silently adopted whatever the registry served on the first cycle after every restart).
//
// newBase is non-empty when a rebuild is warranted. oldBase is the previously-recorded base identity for reporting (may be empty when staleness is detected on the first cycle after a restart). verified is true when the outcome came from the layer check rather than the digest fallback.
func checkBuildUpdate(ctx context.Context, cli DockerClient, info ContainerInfo, resolveAuth AuthResolver) (oldBase, newBase string, verified bool, err error) {
	if info.BaseImage == "" {
		return "", "", false, fmt.Errorf("container %s has build mode but no resolvable base image", info.Name)
	}

	// Pull the base image (the only registry pull build mode ever issues).
	baseDigest, _, err := pullImage(ctx, cli, info.BaseImage, resolveAuth)
	if err != nil {
		return "", "", false, fmt.Errorf("pulling base image %s for %s: %w", info.BaseImage, info.Name, err)
	}

	key := buildStateKey(info)
	prev, seen := lookupBaseDigest(key)

	if !isPrefixIncapable(key) {
		if stale, ok := derivedImageStale(ctx, cli, info); ok {
			if !stale {
				// Verified current: the running image extends the base we pulled.
				recordBuiltBase(info, baseDigest)
				return baseDigest, "", true, nil
			}
			return prev, baseDigest, true, nil
		}
	}

	if !seen {
		// First cycle: adopt the current base as the built-from baseline.
		recordBuiltBase(info, baseDigest)
		return baseDigest, "", false, nil
	}

	if baseDigest != prev {
		return prev, baseDigest, false, nil
	}

	return prev, "", false, nil
}

// derivedImageStale is the layer-prefix ground-truth check. It inspects the freshly pulled base image and the image the service's container runs, and reports the container's image stale. This happens when the base's layers are not a prefix of its layers. ok is false when either side's layers cannot be determined, in which
// case the caller must fall back to digest comparison.
func derivedImageStale(ctx context.Context, cli DockerClient, info ContainerInfo) (stale, ok bool) {
	baseLayers := imageLayersByRef(ctx, cli, info.BaseImage)
	derivedLayers := imageLayersByRef(ctx, cli, runningImageID(ctx, cli, info))
	if len(baseLayers) == 0 || len(derivedLayers) == 0 {
		return false, false
	}
	return !isLayerPrefix(baseLayers, derivedLayers), true
}

// isLayerPrefix reports whether base's RootFS layer diff IDs are a prefix of
// derived's -- the definition of "derived was built from this base".
func isLayerPrefix(base, derived []string) bool {
	if len(base) == 0 || len(derived) < len(base) {
		return false
	}
	for i, l := range base {
		if derived[i] != l {
			return false
		}
	}
	return true
}

// imageIDAndLayers inspects an image by any reference (tag, digest, or
// content ID), returning its content ID and RootFS layer diff IDs. Zero
// values mean the image could not be inspected.
func imageIDAndLayers(ctx context.Context, cli DockerClient, ref string) (id string, layers []string) {
	if ref == "" {
		return "", nil
	}
	inspect, _, err := cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		return "", nil
	}
	return inspect.ID, inspect.RootFS.Layers
}

// imageLayersByRef returns an image's RootFS layer diff IDs.
func imageLayersByRef(ctx context.Context, cli DockerClient, ref string) []string {
	_, layers := imageIDAndLayers(ctx, cli, ref)
	return layers
}

// lookupBaseDigest returns the recorded base identity for a service, and
// whether one has been recorded at all.
func lookupBaseDigest(key string) (string, bool) {
	baseDigestStore.Lock()
	defer baseDigestStore.Unlock()
	digest, seen := baseDigestStore.digests[key]
	return digest, seen
}

// recordBuiltBase records the base identity the derived image was built from
// (or verified against), so later cycles can report the old->new transition.
// The digest fallback compares against it.
func recordBuiltBase(info ContainerInfo, baseDigest string) {
	if baseDigest == "" {
		return
	}
	key := buildStateKey(info)
	baseDigestStore.Lock()
	baseDigestStore.digests[key] = baseDigest
	baseDigestStore.Unlock()
}

// rebuildAndRecreate rebuilds the service's image. Via `docker compose build --pull` and, only if the rebuild produced a different image than the one the container runs, recreates the service via `docker compose up -d`. Mirrors the "only recreate on real change" behavior of image mode: a cache-hit rebuild that yields the same image is a no-op (no churn). After a successful rebuild it records the new base identity so the next cycle is a
// no-op.
//
// verifyPrefix is true when the rebuild was triggered by the layer-prefix check. In that case a completed rebuild whose image STILL does not extend the base proves the build is prefix-incapable. The service is switched to digest tracking so the layer check cannot rebuild it in a loop.
//
// It honors the post-update health check by polling the recreated container. A failure goes back to the image the service ran before the rebuild, through rollBack.
func rebuildAndRecreate(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, newBase string, verifyPrefix bool) (changed bool, err error) {
	target := composeTargetFor(info)
	if len(target.ConfigFiles) == 0 {
		return false, fmt.Errorf("container %s: no compose config files (com.docker.compose.project.config_files)", info.Name)
	}
	if info.ComposeService == "" {
		return false, fmt.Errorf("container %s: no compose service label", info.Name)
	}

	// Pin, before the rebuild, the image the container runs and the reference it was created.
	runningID, derivedRef := serviceContainerState(ctx, cli, info)
	old, err := cli.ContainerInspect(ctx, info.ID)
	if err != nil {
		return false, fmt.Errorf("inspecting container %s: %w", info.Name, err)
	}

	log.Printf("container %s: rebuilding service %s (base %s changed)", info.Name, info.ComposeService, shortID(newBase))
	if err := runner.Build(ctx, target); err != nil {
		return false, fmt.Errorf("building %s: %w", info.ComposeService, err)
	}

	// What the rebuild produced: the image the derived tag points at NOW.
	builtID, builtLayers := imageIDAndLayers(ctx, cli, derivedRef)
	if builtID != "" && runningID != "" && builtID == runningID {
		// Cache hit: the rebuild produced the identical image.
		log.Printf("container %s: rebuild produced identical image %s; not recreating", info.Name, shortID(builtID))
		if verifyPrefix {
			// The layer check flagged the running image as stale.
			markPrefixIncapable(info)
		}
		recordBuiltBase(info, newBase)
		return false, nil
	}

	log.Printf("container %s: recreating service %s on rebuilt image", info.Name, info.ComposeService)
	if err := runner.Up(ctx, target); err != nil {
		cause := fmt.Errorf("recreating %s: %w", info.ComposeService, err)
		if containerUnchanged(ctx, cli, info.ID, runningID) {
			return false, cause
		}
		return true, rollBack(ctx, cli, runner, info, old, cause)
	}

	// Post-update health gate: compose recreated the container under the same
	// service; verify the new container is healthy (or, lacking a healthcheck,
	// stays running).
	if newID := currentServiceContainerID(ctx, cli, info); newID != "" {
		if herr := waitPostUpdateHealthy(ctx, cli, newID, info); herr != nil {
			return true, rollBack(ctx, cli, runner, info, old, fmt.Errorf("container %s rebuilt but not healthy: %w", info.Name, herr))
		}
	}

	if verifyPrefix && len(builtLayers) > 0 {
		if baseLayers := imageLayersByRef(ctx, cli, info.BaseImage); len(baseLayers) > 0 && !isLayerPrefix(baseLayers, builtLayers) {
			// The rebuild completed on the new base and its image still does not start with the base's layers (e.g. `FROM scratch` + `COPY --from`).
			markPrefixIncapable(info)
		}
	}

	recordBuiltBase(info, newBase)
	log.Printf("container %s: rebuilt and recreated on new base %s", info.Name, shortID(newBase))
	return true, nil
}

// serviceContainerState inspects the service's current container once and
// returns. Both the content ID of the image it runs ("" if undeterminable)
// and the image reference it was created with (e.g. "opencode:local". The tag
// `compose build` re-points. Falls back to info.Image).
func serviceContainerState(ctx context.Context, cli DockerClient, info ContainerInfo) (runningID, imageRef string) {
	imageRef = info.Image
	inspect, err := cli.ContainerInspect(ctx, currentServiceContainerID(ctx, cli, info))
	if err != nil {
		return "", imageRef
	}
	if inspect.Config != nil && inspect.Config.Image != "" {
		imageRef = inspect.Config.Image
	}
	if inspect.ContainerJSONBase != nil {
		runningID = inspect.Image
	}
	return runningID, imageRef
}

// runningImageID returns the content ID of the image the service's current
// container runs, or "" if it cannot be determined.
func runningImageID(ctx context.Context, cli DockerClient, info ContainerInfo) string {
	id, _ := serviceContainerState(ctx, cli, info)
	return id
}

// currentServiceContainerID returns the container ID backing the build-mode
// service. After a compose recreate the info.ID is gone, so we re-list and
// match on the compose project+service labels. Falls back to info.ID when no
// match is found (e.g. before the first recreate).
func currentServiceContainerID(ctx context.Context, cli DockerClient, info ContainerInfo) string {
	list, err := listAllContainers(ctx, cli)
	if err != nil {
		return info.ID
	}
	for _, c := range list {
		if c.Labels["com.docker.compose.project"] == info.ComposeProject &&
			c.Labels["com.docker.compose.service"] == info.ComposeService {
			return c.ID
		}
	}
	return info.ID
}
