// restorePrevious puts a compose service back on the image it ran before a failed update, and proves that it did.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/wow-look-at-my/go-containers/set"
)

// failedSuffix names a failed container while its replacement is created.
const failedSuffix = "-failed"

// rollBack puts the service back on the container it ran before a failed
// update and folds the outcome into cause. It says "rolled back" only for a
// previous image that is running and healthy again.
func rollBack(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, old types.ContainerJSON, cause error) error {
	// Cancel-proof: a shutdown mid-update must not strand the service.
	rctx := context.WithoutCancel(ctx)
	if old.ContainerJSONBase == nil || old.Image == "" {
		return rollbackFailed(info, cause, errors.New("previous image unknown"))
	}
	if err := restorePrevious(rctx, cli, runner, info, old); err != nil {
		return rollbackFailed(info, cause, err)
	}
	log.Printf("container %s: rolled back to previous image %s", info.Name, shortID(old.Image))
	return &failedImageError{fmt.Errorf("%w; rolled back to previous image %s", cause, shortID(old.Image))}
}

// rollbackFailed is the error for an update that failed and could not be undone.
func rollbackFailed(info ContainerInfo, cause, err error) error {
	return &failedImageError{fmt.Errorf("%w; ROLLBACK FAILED, %s may be down: %w", cause, info.Name, err)}
}

// composeNumberLabel tells the replicas of one compose service apart.
const composeNumberLabel = "com.docker.compose.container-number"

// restorePrevious puts a compose service back on the image old ran.
//
// Compose goes first, with pulls off. A service with `pull_policy: always`
// otherwise fetches the failed image again and moves the tag back onto it.
// That restarts the failed container. Compose exits 0 for that, so its exit code
// proves nothing. The container is inspected instead.
//
// When compose does not get there, the container is rebuilt from the config
// it had before the update. That needs nothing from the compose file, which
// can itself be what broke the service, or can name another image.
func restorePrevious(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, old types.ContainerJSON) error {
	ref := restoreReference(ctx, cli, old)

	composeErr := runner.UpNoDepsNoPull(ctx, composeTargetFor(info))
	if composeErr == nil {
		composeErr = verifyRestored(ctx, cli, info, currentServiceContainerID(ctx, cli, info), old.Image)
	}
	if composeErr == nil {
		return nil
	}

	log.Printf("container %s: compose did not restore the previous image (%v); restoring the container from its saved config", info.Name, composeErr)
	id, err := restoreFromInspect(ctx, cli, info, old, ref)
	if err == nil {
		err = verifyRestored(ctx, cli, info, id, old.Image)
	}
	if err != nil {
		return fmt.Errorf("through compose: %v; from the saved config: %w", composeErr, err)
	}
	return nil
}

// restoreReference re-points the service's tag at the image old ran and
// returns a reference that resolves to that image. The tag is preferred, so
// later cycles still see updates. A digest reference cannot be tagged, and
// then the image's own ID is the only name left.
func restoreReference(ctx context.Context, cli DockerClient, old types.ContainerJSON) string {
	if old.Config == nil || !hasRepository(old.Config.Image) {
		return old.Image
	}
	ref := old.Config.Image
	if strings.Contains(ref, "@") {
		if id, _ := imageIDAndLayers(ctx, cli, ref); id == old.Image {
			return ref
		}
		return old.Image
	}
	if err := cli.ImageTag(ctx, old.Image, ref); err != nil {
		log.Printf("re-tagging %s as %s failed, restoring by image ID: %v", shortID(old.Image), ref, err)
		return old.Image
	}
	return ref
}

// verifyRestored reports why the container is not the previous image, up and
// healthy, or nil when it is.
func verifyRestored(ctx context.Context, cli DockerClient, info ContainerInfo, id, imageID string) error {
	inspect, err := cli.ContainerInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("inspecting the restored container: %w", err)
	}
	if inspect.ContainerJSONBase == nil || inspect.Image != imageID {
		running := "an unknown image"
		if inspect.ContainerJSONBase != nil {
			running = "image " + shortID(inspect.Image)
		}
		return fmt.Errorf("container %s is on %s, not on the previous image %s", shortID(id), running, shortID(imageID))
	}
	if err := waitPostUpdateHealthy(ctx, cli, id, info); err != nil {
		return fmt.Errorf("the previous image %s is back but not healthy: %w", shortID(imageID), err)
	}
	return nil
}

// restoreFromInspect brings the pre-update container back without compose and
// returns its ID. The failed container is kept under another name until the
// replacement is created. A failure here then never leaves the service with no
// container. No later cycle could see such a service.
func restoreFromInspect(ctx context.Context, cli DockerClient, info ContainerInfo, old types.ContainerJSON, ref string) (string, error) {
	others, oldPresent, err := replicaContainers(ctx, cli, info)
	if err != nil {
		return "", err
	}
	if oldPresent {
		// Compose stopped before it removed the original, so that one is the restore.
		for _, id := range others {
			if err := cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true}); err != nil {
				return "", fmt.Errorf("removing failed container %s: %w", shortID(id), err)
			}
		}
		if err := cli.ContainerStart(ctx, info.ID, container.StartOptions{}); err != nil {
			return "", fmt.Errorf("starting the original container: %w", err)
		}
		return info.ID, nil
	}
	if old.Config == nil || old.ContainerJSONBase == nil || old.HostConfig == nil {
		return "", errors.New("the saved container config is incomplete")
	}

	// undo gives the service its failed container back, so it is still monitored.
	renamed := false
	undo := func() {
		if len(others) == 0 {
			return
		}
		if renamed {
			if err := cli.ContainerRename(ctx, others[0], info.Name); err != nil {
				log.Printf("ERROR container %s: could not rename %s back: %v", info.Name, shortID(others[0]), err)
			}
		}
		if err := cli.ContainerStart(ctx, others[0], container.StartOptions{}); err != nil {
			log.Printf("ERROR container %s: could not start %s again: %v", info.Name, shortID(others[0]), err)
		}
	}
	for i, id := range others {
		timeout := 30
		if err := cli.ContainerStop(ctx, id, container.StopOptions{Timeout: &timeout}); err != nil {
			undo()
			return "", fmt.Errorf("stopping failed container %s: %w", shortID(id), err)
		}
		if err := cli.ContainerRename(ctx, id, fmt.Sprintf("%s%s-%d", info.Name, failedSuffix, i)); err != nil {
			undo()
			return "", fmt.Errorf("renaming failed container %s: %w", shortID(id), err)
		}
		renamed = true
	}

	config, hostConfig, networking := savedConfig(old, ref)
	created, err := cli.ContainerCreate(ctx, config, hostConfig, networking, nil, info.Name)
	if err != nil {
		undo()
		return "", fmt.Errorf("creating the previous container: %w", err)
	}
	if err := cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		if rmErr := cli.ContainerRemove(ctx, created.ID, container.RemoveOptions{Force: true}); rmErr != nil {
			return "", fmt.Errorf("starting the previous container: %w; removing it: %v", err, rmErr)
		}
		undo()
		return "", fmt.Errorf("starting the previous container: %w", err)
	}
	for _, id := range others {
		if err := cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true}); err != nil {
			log.Printf("ERROR container %s: could not remove failed container %s: %v", info.Name, shortID(id), err)
		}
	}
	return created.ID, nil
}

// replicaContainers lists the containers that stand in for info's replica of
// the service, and reports whether info's own container still exists.
func replicaContainers(ctx context.Context, cli DockerClient, info ContainerInfo) (others []string, oldPresent bool, err error) {
	list, err := listAllContainers(ctx, cli)
	if err != nil {
		return nil, false, fmt.Errorf("listing containers: %w", err)
	}
	for _, c := range list {
		if c.ID == info.ID {
			oldPresent = true
			continue
		}
		if c.Labels["com.docker.compose.project"] != info.ComposeProject ||
			c.Labels["com.docker.compose.service"] != info.ComposeService ||
			c.Labels["com.docker.compose.oneoff"] == "True" ||
			c.Labels[composeNumberLabel] != info.Labels[composeNumberLabel] {
			continue
		}
		others = append(others, c.ID)
	}
	return others, oldPresent, nil
}

// savedConfig turns the inspect of a container into the request that creates
// it again on ref. Nothing in old is changed.
func savedConfig(old types.ContainerJSON, ref string) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	config := *old.Config
	config.Image = ref
	hostConfig := *old.HostConfig
	hostConfig.Mounts = append([]mount.Mount(nil), old.HostConfig.Mounts...)
	if hostConfig.NetworkMode.IsContainer() {
		// The hostname belongs to the other container, and the daemon refuses a second claim.
		config.Hostname = ""
	}

	// An anonymous volume is only in Mounts. Without it the container starts on an empty one.
	declared := set.New[string]()
	for _, b := range hostConfig.Binds {
		if parts := strings.Split(b, ":"); len(parts) > 1 {
			declared.Add(parts[1])
		}
	}
	for _, m := range hostConfig.Mounts {
		declared.Add(m.Target)
	}
	for _, m := range old.Mounts {
		if m.Type == mount.TypeVolume && m.Name != "" && !declared.Contains(m.Destination) {
			hostConfig.Mounts = append(hostConfig.Mounts, mount.Mount{
				Type: mount.TypeVolume, Source: m.Name, Target: m.Destination, ReadOnly: !m.RW,
			})
		}
	}

	networking := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
	if old.NetworkSettings != nil && !hostConfig.NetworkMode.IsContainer() {
		for name, n := range old.NetworkSettings.Networks {
			networking.EndpointsConfig[name] = &network.EndpointSettings{
				Aliases: n.Aliases, IPAMConfig: n.IPAMConfig, Links: n.Links, DriverOpts: n.DriverOpts,
			}
		}
	}
	return &config, &hostConfig, networking
}
