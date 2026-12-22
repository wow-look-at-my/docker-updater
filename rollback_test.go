package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wow-look-at-my/go-containers/set"
)

var (
	goodImage  = "sha256:" + strings.Repeat("a", 64)
	badImage   = "sha256:" + strings.Repeat("b", 64)
	newerImage = "sha256:" + strings.Repeat("c", 64)
)

// hostContainer is one container of a fakeHost.
type hostContainer struct {
	name    string
	image   string
	running bool
	config  *container.Config
	host    *container.HostConfig
	mounts  []types.MountPoint
}

// fakeHost models what decides a rollback: where the registry's tag points,
// where the local tag points, and which image the container runs. Compose on it
// honors `pull_policy: always`, so it moves the local tag as the real one does.
type fakeHost struct {
	registry   string
	local      string
	pullAlways bool
	broken     set.Set[string]
	containers map[string]*hostContainer
	next       int

	ups, upsNoPull int
	noPullErr      error // compose fails with pulls off
	noPullNoop     bool  // compose exits 0 and changes nothing
	createErr      error // the daemon refuses to create a container
}

// newFakeHost runs goodImage while the registry serves badImage, which is broken.
func newFakeHost() *fakeHost {
	return &fakeHost{
		registry: badImage, local: goodImage, pullAlways: true,
		broken: set.Of(badImage),
		containers: map[string]*hostContainer{oldServiceContainerID: {
			name: "claude-host-server", image: goodImage, running: true,
			config: &container.Config{Image: serviceImageRef, Labels: serviceLabels(), Env: []string{"OLD=1"}},
			host:   &container.HostConfig{Binds: []string{"/srv/data:/data:rw"}},
			mounts: []types.MountPoint{
				{Type: mount.TypeBind, Source: "/srv/data", Destination: "/data", RW: true},
				{Type: mount.TypeVolume, Name: "anon123", Destination: "/cache", RW: true},
			},
		}},
	}
}

func serviceLabels() map[string]string {
	return map[string]string{
		"com.docker.compose.project": "claude-host",
		"com.docker.compose.service": "server",
	}
}

func (h *fakeHost) create(name, img string, cfg *container.Config, hc *container.HostConfig) string {
	h.next++
	id := fmt.Sprintf("replacement-%d", h.next)
	h.containers[id] = &hostContainer{name: name, image: img, config: cfg, host: hc}
	return id
}

// converge is `docker compose up` for the one service.
func (h *fakeHost) converge() {
	for id, c := range h.containers {
		if c.image == h.local {
			c.running = true
			return
		}
		delete(h.containers, id)
	}
	id := h.create("claude-host-server", h.local, &container.Config{Image: serviceImageRef, Labels: serviceLabels()}, &container.HostConfig{})
	h.containers[id].running = true
}

func (h *fakeHost) runner() *fakeComposeRunner {
	return &fakeComposeRunner{
		onUpNoDeps: func() {
			h.ups++
			if h.pullAlways {
				h.local = h.registry
			}
			h.converge()
		},
		upNoDepsNoPull: func() error {
			h.upsNoPull++
			if h.noPullErr != nil || h.noPullNoop {
				return h.noPullErr
			}
			h.converge()
			return nil
		},
	}
}

func (h *fakeHost) resolve(ref string) string {
	if ref == serviceImageRef {
		return h.local
	}
	return ref
}

func (h *fakeHost) client() *mockDocker {
	return &mockDocker{
		containerListFn: func(_ context.Context, _ container.ListOptions) ([]types.Container, error) {
			var out []types.Container
			for id, c := range h.containers {
				out = append(out, types.Container{ID: id, Names: []string{"/" + c.name}, Labels: c.config.Labels})
			}
			return out, nil
		},
		containerInspectFn: func(_ context.Context, id string) (types.ContainerJSON, error) {
			c, ok := h.containers[id]
			if !ok {
				return types.ContainerJSON{}, errors.New("no such container: " + id)
			}
			health := "healthy"
			if h.broken.Contains(c.image) {
				health = "unhealthy"
			}
			return types.ContainerJSON{
				ContainerJSONBase: &types.ContainerJSONBase{
					Image: c.image, HostConfig: c.host,
					State: &types.ContainerState{Running: c.running, StartedAt: time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
						Health: &types.Health{Status: health}},
				},
				Config: c.config, Mounts: c.mounts, NetworkSettings: &types.NetworkSettings{},
			}, nil
		},
		containerCreateFn: func(_ context.Context, cfg *container.Config, hc *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
			if h.createErr != nil {
				return container.CreateResponse{}, h.createErr
			}
			for _, c := range h.containers {
				if c.name == name {
					return container.CreateResponse{}, errors.New("name already in use: " + name)
				}
			}
			return container.CreateResponse{ID: h.create(name, h.resolve(cfg.Image), cfg, hc)}, nil
		},
		containerStartFn: func(_ context.Context, id string, _ container.StartOptions) error {
			h.containers[id].running = true
			return nil
		},
		containerStopFn: func(_ context.Context, id string, _ container.StopOptions) error {
			h.containers[id].running = false
			return nil
		},
		containerRenameFn: func(_ context.Context, id, name string) error {
			h.containers[id].name = name
			return nil
		},
		containerRemoveFn: func(_ context.Context, id string, _ container.RemoveOptions) error {
			delete(h.containers, id)
			return nil
		},
		imageTagFn: func(_ context.Context, source, _ string) error {
			h.local = source
			return nil
		},
		imagePullFn: func(_ context.Context, _ string, _ image.PullOptions) (io.ReadCloser, error) {
			h.local = h.registry
			return io.NopCloser(strings.NewReader("")), nil
		},
		imageInspectFn: func(_ context.Context, ref string) (types.ImageInspect, []byte, error) {
			id := h.resolve(ref)
			return types.ImageInspect{ID: id, RepoDigests: []string{"oci.example.test/app@" + id}}, nil, nil
		},
	}
}

// service returns the one container the host must be left with.
func (h *fakeHost) service(t *testing.T) (string, *hostContainer) {
	t.Helper()
	require.Len(t, h.containers, 1, "exactly one container must be left")
	for id, c := range h.containers {
		return id, c
	}
	return "", nil
}

// cycle runs one image check of the service as it is now.
func (h *fakeHost) cycle(t *testing.T, cfg Config, edit func(*ContainerInfo)) UpdateResult {
	t.Helper()
	id, c := h.service(t)
	info := composeServiceInfo()
	info.ID, info.ImageDigest, info.State = id, c.image, "running"
	info.Labels = map[string]string{composeConfigHashLabel: "file-1"}
	if edit != nil {
		edit(&info)
	}
	return checkAndUpdateImage(context.Background(), h.client(), h.runner(), info, cfg, UpdateResult{Container: info}, newAuthResolver(nil))
}

// The claude-host outage: `pull_policy: always` made the rollback's own
// `compose up` fetch the broken image again, and the log said "rolled back".
func TestRollbackSurvivesPullPolicyAlways(t *testing.T) {
	h := newFakeHost()

	err := recreateViaCompose(context.Background(), h.client(), h.runner(), composeServiceInfo())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not healthy after update")
	assert.Contains(t, err.Error(), "rolled back to previous image")
	_, c := h.service(t)
	assert.Equal(t, goodImage, c.image, "the service must run the image that worked")
	assert.True(t, c.running)
	assert.Equal(t, goodImage, h.local, "the tag must point at the image that worked")
	assert.Equal(t, 1, h.ups, "only the update itself may pull")
	assert.Equal(t, 1, h.upsNoPull)
}

// Compose can fail, or exit 0 and leave the broken container. Neither may end
// the rollback: the container comes back from its saved config.
func TestRollbackFallsBackToTheSavedConfig(t *testing.T) {
	cases := map[string]func(*fakeHost){
		"compose fails":                    func(h *fakeHost) { h.noPullErr = errors.New("compose config invalid") },
		"compose exits 0, changes nothing": func(h *fakeHost) { h.noPullNoop = true },
	}
	for name, breakCompose := range cases {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost()
			breakCompose(h)

			err := recreateViaCompose(context.Background(), h.client(), h.runner(), composeServiceInfo())

			require.Error(t, err)
			assert.Contains(t, err.Error(), "rolled back to previous image")
			_, c := h.service(t)
			assert.Equal(t, goodImage, c.image)
			assert.True(t, c.running)
			assert.Equal(t, "claude-host-server", c.name)
			assert.Equal(t, serviceImageRef, c.config.Image, "a tag keeps the container updatable")
			assert.Equal(t, []string{"OLD=1"}, c.config.Env, "the saved config comes back, not the file's")
			assert.Equal(t, serviceLabels(), c.config.Labels, "compose must still own the container")
			assert.Equal(t, []string{"/srv/data:/data:rw"}, c.host.Binds)
			assert.Equal(t, []mount.Mount{{Type: mount.TypeVolume, Source: "anon123", Target: "/cache"}}, c.host.Mounts,
				"the anonymous volume must be attached again")
		})
	}
}

// A rollback that did not bring a healthy container back must never say it did.
func TestRollbackThatFailsSaysSo(t *testing.T) {
	h := newFakeHost()
	h.broken.Add(goodImage)

	err := recreateViaCompose(context.Background(), h.client(), h.runner(), composeServiceInfo())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ROLLBACK FAILED")
	assert.Contains(t, err.Error(), "back but not healthy")
	assert.NotContains(t, err.Error(), "rolled back to")
}

// When nothing can be created, the failed container keeps its name. A service
// with no container at all is one no later cycle can see or repair.
func TestRollbackNeverLeavesTheServiceWithoutAContainer(t *testing.T) {
	h := newFakeHost()
	h.noPullErr = errors.New("compose config invalid")
	h.createErr = errors.New("daemon says no")

	err := recreateViaCompose(context.Background(), h.client(), h.runner(), composeServiceInfo())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ROLLBACK FAILED")
	assert.Contains(t, err.Error(), "daemon says no")
	_, c := h.service(t)
	assert.Equal(t, "claude-host-server", c.name)
	assert.True(t, c.running)
}

// Compose that stops the original and then dies leaves it there to start again.
func TestRollbackRestartsTheOriginalWhenItStillExists(t *testing.T) {
	h := newFakeHost()
	h.noPullErr = errors.New("compose config invalid")
	runner := h.runner()
	runner.upNoDepsErr = errors.New("compose died")
	runner.onUpNoDeps = func() { h.containers[oldServiceContainerID].running = false }

	err := recreateViaCompose(context.Background(), h.client(), runner, composeServiceInfo())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolled back to previous image")
	id, c := h.service(t)
	assert.Equal(t, oldServiceContainerID, id)
	assert.True(t, c.running)
}

// After a rollback the broken image is still the newest one. Trying it again
// every cycle takes the service down every cycle.
func TestFailedImageIsHeld(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeHost)
		edit  func(*ContainerInfo)
		tried bool
	}{
		{name: "same image waits"},
		{name: "a newer image goes ahead", setup: func(h *fakeHost) { h.registry = newerImage }, tried: true},
		{name: "a force update goes ahead", edit: func(i *ContainerInfo) { i.Force = true }, tried: true},
		{name: "a queued recreate goes ahead", edit: func(i *ContainerInfo) { i.ComposeRecreateQueued = true }, tried: true},
		{name: "a container that is down goes ahead", edit: func(i *ContainerInfo) { i.State = "restarting" }, tried: true},
		{name: "an edited compose file goes ahead", edit: func(i *ContainerInfo) { i.Labels[composeConfigHashLabel] = "file-2" }, tried: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost()
			cfg := Config{failed: newFailedImages()}

			first := h.cycle(t, cfg, nil)
			require.ErrorContains(t, first.Error, "rolled back to previous image")
			assert.False(t, first.Held, "the first failure is news")
			require.Equal(t, 1, h.ups)

			if tc.setup != nil {
				tc.setup(h)
			}
			second := h.cycle(t, cfg, tc.edit)
			assert.Equal(t, !tc.tried, second.Held)
			if tc.tried {
				assert.Equal(t, 2, h.ups)
				return
			}
			assert.Equal(t, 1, h.ups, "the service must not be taken down again")
			require.ErrorContains(t, second.Error, "is held until a newer image")
			assert.Equal(t, badImage, second.NewRef, "the dashboard still offers the forced update")
			_, c := h.service(t)
			assert.Equal(t, goodImage, c.image)
		})
	}
}

// An update that failed before it touched the container cost nothing, so it is
// tried again.
func TestUntouchedContainerIsNotHeld(t *testing.T) {
	h := newFakeHost()
	cfg := Config{failed: newFailedImages()}
	id, c := h.service(t)
	info := composeServiceInfo()
	info.ID, info.ImageDigest = id, c.image

	for want := 1; want <= 2; want++ {
		runner := &fakeComposeRunner{upNoDepsErr: errors.New("registry unreachable")}
		r := checkAndUpdateImage(context.Background(), h.client(), runner, info, cfg, UpdateResult{Container: info}, newAuthResolver(nil))
		require.Error(t, r.Error)
		assert.False(t, r.Held)
		assert.Equal(t, 1, runner.upNoDepsCalls)
	}
}

// A container left on a broken image matches the registry. "Up to date" is the
// wrong answer until it is healthy.
func TestBrokenNewestImageIsNotUpToDate(t *testing.T) {
	h := newFakeHost()
	h.noPullNoop = true
	h.createErr = errors.New("daemon says no")
	cfg := Config{failed: newFailedImages()}

	require.ErrorContains(t, h.cycle(t, cfg, nil).Error, "ROLLBACK FAILED")
	_, c := h.service(t)
	require.Equal(t, badImage, c.image)
	// The failed rollback re-tagged the old image; the next pull moves the tag back.

	r := h.cycle(t, cfg, nil)
	require.ErrorContains(t, r.Error, "it is not healthy")
	assert.True(t, r.Held)
	assert.NoError(t, h.cycle(t, cfg, func(i *ContainerInfo) { i.ComposeRecreateQueued = true }).Error,
		"an error here would block the operator's queued recreate")

	h.broken.Clear()
	assert.NoError(t, h.cycle(t, cfg, nil).Error, "a container that recovered is up to date")
}

// The health gate the update failed still decides whether the container
// recovered. A process that merely runs is not an app that serves.
func TestStillBrokenAsksTheFailedHealthGate(t *testing.T) {
	t.Serial()
	saved := stillBrokenTimeout
	stillBrokenTimeout = 100 * time.Millisecond
	t.Cleanup(func() { stillBrokenTimeout = saved })
	var status atomic.Int64
	status.Store(http.StatusServiceUnavailable)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }))
	t.Cleanup(srv.Close)
	h := newFakeHost()
	gate := composeServiceInfo()
	gate.HealthCheckURL = srv.URL

	require.ErrorContains(t, stillBroken(context.Background(), h.client(), oldServiceContainerID, gate), "timed out")
	status.Store(http.StatusOK)
	require.NoError(t, stillBroken(context.Background(), h.client(), oldServiceContainerID, gate))
}

// A rebuild that comes up broken goes back to the image that ran before it.
func TestRebuildRollsBackOnUnhealthy(t *testing.T) {
	h := newFakeHost()
	runner := h.runner()
	runner.onBuild = func() { h.local = badImage }
	runner.onUp = h.converge

	changed, err := rebuildAndRecreate(context.Background(), h.client(), runner, composeServiceInfo(), "sha256:newbase", false)

	assert.True(t, changed)
	require.ErrorContains(t, err, "rebuilt but not healthy")
	assert.Contains(t, err.Error(), "rolled back to previous image")
	_, c := h.service(t)
	assert.Equal(t, goodImage, c.image)
	assert.True(t, c.running)
}

// Repeats of one failure are not sent again every cycle.
func TestHeldUpdateIsNotNotifiedAgain(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts.Add(1) }))
	t.Cleanup(srv.Close)
	cfg := Config{WebhookURL: srv.URL, WebhookType: "generic"}

	sendWebhookNotifications(cfg, []UpdateResult{{Error: errors.New("boom")}})
	assert.Equal(t, int64(1), posts.Load())
	sendWebhookNotifications(cfg, []UpdateResult{{Error: errors.New("boom"), Held: true}})
	assert.Equal(t, int64(1), posts.Load())
}

// `--pull never` is what overrides the file's pull_policy, so it must reach the
// command line of the rollback.
func TestUpNoDepsNoPullArgs(t *testing.T) {
	t.Serial()
	captureComposeLog(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "docker-compose.yml")
	require.NoError(t, os.WriteFile(file, []byte("services: {}\n"), 0o644))
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+argsFile+"\"\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.NoError(t, execComposeRunner{}.UpNoDepsNoPull(context.Background(), composeTarget{
		ConfigFiles: []string{file}, WorkingDir: dir, Project: "claude-host", Service: "server",
	}))

	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, []string{"compose", "-f", file, "--project-directory", dir, "-p", "claude-host",
		"up", "-d", "--no-deps", "--pull", "never", "server"}, strings.Split(strings.TrimSpace(string(raw)), "\n"))
}
