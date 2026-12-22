// composeManaged reports whether a container was created by docker compose and carries enough project metadata.

package main

import (
	"context"
	"fmt"
	"log"
)

// composeManaged reports whether a container was created by docker compose
// and carries enough project metadata.
func composeManaged(info ContainerInfo) bool {
	return info.ComposeService != "" && len(splitConfigFiles(info.ComposeConfigFiles)) > 0
}

// recreateViaCompose converges a compose-managed service onto the freshly pulled image with `docker compose up -d --no-deps`. The recreate reads the compose file instead of replaying the container's stored config.
//
// This is the difference between docker-updater and image-swapping updaters. Cloning a container's HostConfig preserves whatever it was created with, so a compose file that gained a mount. Otherwise, an env var never takes effect and an image built to require it fails on every update. Letting compose own the container definition makes the file
// authoritative.
//
// --no-deps keeps the convergence scoped to the service. Recreating a dependency (a docker-in-docker daemon holding live containers, a database) merely because a sibling service took a new image would destroy state the update never intended to touch.
//
// The rollback contract of the raw-API path is preserved. The container's whole inspect is kept before compose tears anything down. Any failure afterwards goes through rollBack, which proves the previous image is running and healthy before it says so.
func recreateViaCompose(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo) error {
	target := composeTargetFor(info)
	if len(target.ConfigFiles) == 0 || target.Service == "" {
		return fmt.Errorf("container %s: not compose-managed", info.Name)
	}

	// Pin the running image by content ID before compose replaces the container.
	inspect, err := cli.ContainerInspect(ctx, info.ID)
	if err != nil {
		return fmt.Errorf("inspecting container %s: %w", info.Name, err)
	}
	if inspect.ContainerJSONBase == nil {
		return fmt.Errorf("the inspect of container %s is empty", info.Name)
	}

	log.Printf("container %s: recreating compose service %s (image %s)", info.Name, info.ComposeService, info.Image)
	if err := runner.UpNoDeps(ctx, target); err != nil {
		cause := fmt.Errorf("recreating service %s: %w", info.ComposeService, err)
		// Compose that failed before replacing anything -- an unreadable compose
		// file, an invalid config -- leaves the container running on the image.
		if containerUnchanged(ctx, cli, info.ID, inspect.Image) {
			log.Printf("container %s: compose failed before touching the container; still running on %s", info.Name, shortID(inspect.Image))
			return cause
		}
		return rollBack(ctx, cli, runner, info, inspect, cause)
	}

	// Compose replaced the container, so the ID is gone; re-find the service's current container before gating on health.
	newID := currentServiceContainerID(ctx, cli, info)
	if err := waitPostUpdateHealthy(ctx, cli, newID, info); err != nil {
		log.Printf("container %s: post-update health check failed (%s), rolling back: %v", info.Name, shortID(newID), err)
		return rollBack(ctx, cli, runner, info, inspect, fmt.Errorf("container %s not healthy after update: %w", info.Name, err))
	}

	log.Printf("container %s updated and healthy via compose (%s)", info.Name, shortID(newID))
	if newInspect, err := cli.ContainerInspect(ctx, newID); err == nil {
		if msg := composeSecurityOptGap(ctx, cli, newInspect, info); msg != "" {
			log.Print(msg)
		}
	}
	return nil
}

// containerUnchanged reports whether the pre-update container is still there,
// still running. This is and still on the image it started with — i.e. the
// failed compose invocation was a no-op.
func containerUnchanged(ctx context.Context, cli DockerClient, containerID, imageID string) bool {
	if containerID == "" || imageID == "" {
		return false
	}
	inspect, err := cli.ContainerInspect(ctx, containerID)
	if err != nil {
		return false
	}
	return inspect.State != nil && inspect.State.Running && inspect.Image == imageID
}
