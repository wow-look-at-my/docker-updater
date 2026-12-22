// failedImages remembers the image each container last failed to update to.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// failedImageError marks an update that replaced the container and then
// failed. An update that failed earlier cost no downtime, so it is not marked
// and the next cycle may try it again.
type failedImageError struct{ err error }

func (e *failedImageError) Error() string { return e.err.Error() }
func (e *failedImageError) Unwrap() error { return e.err }

// stillBrokenTimeout bounds one health probe of a container that kept a failed image.
var stillBrokenTimeout = 10 * time.Second

// failedImage is one failed update.
type failedImage struct {
	digest string
	// fileHash is the compose file the update applied, or "" when unknown.
	fileHash string
	at       time.Time
	cause    string
	// info carries the health gate the update failed. A broken container no longer announces its own.
	info ContainerInfo
}

// failedImages remembers the image each container last failed to update to,
// keyed by container name. A rollback that works leaves the failed image as
// the newest one, so without this every cycle takes the service down to try
// it again. It lives in memory: a restarted updater tries the image once more.
// The nil value remembers nothing.
type failedImages struct {
	mu      sync.Mutex
	entries map[string]failedImage
}

func newFailedImages() *failedImages {
	return &failedImages{entries: make(map[string]failedImage)}
}

// record remembers digest when err says the update to it replaced the container.
func (f *failedImages) record(info ContainerInfo, digest string, drift *ComposeDrift, err error) {
	var failed *failedImageError
	if f == nil || !errors.As(err, &failed) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[info.Name] = failedImage{
		digest: digest, fileHash: composeFileHash(info, drift), at: time.Now(), cause: err.Error(), info: info,
	}
}

func (f *failedImages) forget(name string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, name)
}

func (f *failedImages) lookup(name, digest string) (failedImage, bool) {
	if f == nil {
		return failedImage{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry, ok := f.entries[name]
	return entry, ok && entry.digest == digest
}

// composeFileHash is the hash of the compose file as this cycle's drift check
// saw it, or "" when the container has none or the check could not tell.
func composeFileHash(info ContainerInfo, drift *ComposeDrift) string {
	if drift == nil {
		return info.Labels[composeConfigHashLabel]
	}
	return drift.FileHash
}

// hold reports whether the update to digest must wait because it already
// failed, and says so in result. A newer image, an edited compose file and an
// operator's request all release it. A container that is down has nothing to
// lose, so it is not held. Neither is a rolling update: its failure does not
// touch the running container.
func (f *failedImages) hold(info ContainerInfo, digest string, result *UpdateResult) bool {
	down := info.State != "" && info.State != "running" && info.State != "paused"
	if down || info.Force || info.ComposeRecreateQueued || info.Rolling {
		return false
	}
	entry, ok := f.lookup(info.Name, digest)
	if !ok {
		return false
	}
	if now := composeFileHash(info, result.Drift); now != "" && entry.fileHash != "" && now != entry.fileHash {
		return false
	}
	result.Held = true
	result.Error = fmt.Errorf("the update to %s failed at %s and is held until a newer image, a change to the compose file, or a forced update: %s",
		shortRef(digest), entry.at.UTC().Format(time.RFC3339), entry.cause)
	log.Printf("container %s: %v", info.Name, result.Error)
	return true
}

// upToDate finishes the check of a container that already runs the newest
// version. When that version failed its update, no rollback took, and the
// container is still not healthy, the result is an error. "Up to date" on such
// a container hid a crash loop.
func (f *failedImages) upToDate(ctx context.Context, cli DockerClient, info ContainerInfo, digest, status string, result UpdateResult) UpdateResult {
	// A queued recreate from the compose file can be the fix, and an error here blocks it.
	if entry, ok := f.lookup(info.Name, digest); ok && !info.ComposeRecreateQueued {
		if err := stillBroken(ctx, cli, info.ID, entry.info); err != nil {
			result.Held = true
			result.Error = fmt.Errorf("the container still runs %s, which failed its update at %s, and it is not healthy (%w): %s",
				shortRef(digest), entry.at.UTC().Format(time.RFC3339), err, entry.cause)
			log.Printf("container %s: %v", info.Name, result.Error)
			return result
		}
		f.forget(info.Name)
	}
	log.Printf("container %s: %s", info.Name, status)
	return result
}

// stillBroken reports why container id is not healthy now, or nil. gate is the
// health gate its update failed.
func stillBroken(ctx context.Context, cli DockerClient, id string, gate ContainerInfo) error {
	inspect, err := cli.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if inspect.ContainerJSONBase == nil || inspect.State == nil {
		return errors.New("its state is unknown")
	}
	st := inspect.State
	switch {
	case !st.Running || st.Restarting:
		return fmt.Errorf("it is %s", st.Status)
	case st.Health != nil && st.Health.Status != "healthy":
		return fmt.Errorf("its healthcheck says %s", st.Health.Status)
	case time.Since(containerStartedAt(inspect)) < time.Minute:
		return errors.New("it started less than a minute ago")
	}
	if gate.HealthCheckURL == "" && gate.HealthCheckCommand == "" {
		return nil
	}
	gate.HealthCheckTimeout = stillBrokenTimeout
	return waitPostUpdateHealthy(ctx, cli, id, gate)
}
