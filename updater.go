// runUpdateCheck checks all monitored containers for updates and applies them. queue holds the recreates from the compose file that an operator asked for.

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"
)

// runUpdateCheck checks all monitored containers for updates and applies them.
// queue holds the recreates from the compose file that an operator asked for. It may be nil.
func runUpdateCheck(ctx context.Context, cli DockerClient, cfg Config, resolveAuth AuthResolver, queue recreateQueue) []UpdateResult {
	return checkContainers(ctx, cli, cfg, resolveAuth, "", queue)
}

// runForceUpdate checks the one named container and applies any update, or
// queued recreate, it finds. It ignores the pre-update gate and dry-run mode
// for that container.
func runForceUpdate(ctx context.Context, cli DockerClient, cfg Config, resolveAuth AuthResolver, queue recreateQueue, name string) []UpdateResult {
	results := checkContainers(ctx, cli, cfg, resolveAuth, name, queue)
	if len(results) == 0 {
		log.Printf("force update: no monitored container named %s", name)
	}
	return results
}

// checkContainers checks every monitored container, or only the one named by
// force. A forced container skips the pre-update gate and dry-run mode.
func checkContainers(ctx context.Context, cli DockerClient, cfg Config, resolveAuth AuthResolver, force string, queue recreateQueue) []UpdateResult {
	containers, err := listMonitoredContainers(ctx, cli, cfg.Label)
	if err != nil {
		log.Printf("error listing containers: %v", err)
		return nil
	}

	if force != "" {
		var only []ContainerInfo
		for _, info := range containers {
			if info.Name == force {
				info.Force = true
				only = append(only, info)
			}
		}
		containers = only
	}

	if len(containers) == 0 {
		log.Println("no monitored containers found")
		return nil
	}

	log.Printf("checking %d monitored container(s)", len(containers))

	// Join the networks of the containers being checked before probing them.
	attacher := newSelfAttacher(ctx, cli, cfg.SelfContainerID)

	var results []UpdateResult

	for _, info := range containers {
		// Discovery already decided this container cannot be checked. Record
		// that verdict and probe nothing: dialing it or joining its network
		// serves an update that never runs.
		if info.Unmonitorable != "" {
			log.Printf("container %s cannot be updated: %s", info.Name, info.Unmonitorable)
			results = append(results, UpdateResult{
				Container: info,
				CheckedAt: time.Now(),
				DryRun:    cfg.DryRun,
			})
			continue
		}

		var warnings []string
		if w := attacher.ensure(ctx, info); w != "" {
			warnings = append(warnings, w)
		}

		// Discover the standard /.well-known/docker-updater/ endpoints before the mode switch: they fill in the pre-update gate.
		info, wellKnownWarnings := applyWellKnown(ctx, info)
		warnings = append(warnings, wellKnownWarnings...)
		logContainerWarnings(info.Name, warnings)

		drift := checkComposeDrift(ctx, cli, defaultComposeRunner, info, cfg)
		info.ComposeRecreateQueued = recreateApproved(queue, info.Name, drift)
		result := UpdateResult{
			Container: info,
			CheckedAt: time.Now(),
			DryRun:    dryRun(cfg, info),
			Warnings:  warnings,
			Drift:     drift,
		}

		switch info.Mode {
		case UpdateModeImage:
			result = checkAndUpdateImage(ctx, cli, defaultComposeRunner, info, cfg, result, resolveAuth)
		case UpdateModeGit:
			result = checkAndUpdateGit(ctx, cli, defaultComposeRunner, info, cfg, result)
		case UpdateModeBuild:
			result = checkAndUpdateBuild(ctx, cli, defaultComposeRunner, info, cfg, result, resolveAuth)
		default:
			result.Container.Unmonitorable = fmt.Sprintf("unknown update mode %q", info.Mode)
			log.Printf("container %s cannot be updated: %s", info.Name, result.Container.Unmonitorable)
		}
		result = applyComposeDrift(ctx, cli, defaultComposeRunner, info, cfg, result)
		result = explainCheckFailure(info, result)
		settleQueuedRecreate(queue, info.Name, result.Drift)

		results = append(results, result)
	}

	return results
}

func checkAndUpdateImage(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, cfg Config, result UpdateResult, resolveAuth AuthResolver) UpdateResult {
	result.OldRef = info.ImageDigest

	newDigest, fetched, err := checkImageUpdate(ctx, cli, info, resolveAuth)
	if err != nil {
		result.Error = err
		result.CheckFailed = true
		log.Printf("container %s: error checking image: %v", info.Name, err)
		return result
	}

	// Pulled reflects whether the pull fetched a newer image, not merely that a pull check ran.
	result.Pulled = fetched

	if newDigest == "" {
		return cfg.failed.upToDate(ctx, cli, info, info.ImageDigest, "image up-to-date", result)
	}

	result.NewRef = newDigest
	result.NewCommit, result.NewCommitURL = pulledCommit(ctx, cli, info.Image)
	log.Printf("container %s: image update available (%s -> %s)", info.Name, shortID(info.ImageDigest), shortID(newDigest))

	if cfg.failed.hold(info, newDigest, &result) {
		return result
	}

	if reason := preCheckRefuses(ctx, cli, info); reason != "" {
		result.Skipped = true
		result.SkipReason = reason
		log.Printf("container %s: pre-check failed, skipping update: %s", info.Name, reason)
		return result
	}

	if dryRun(cfg, info) {
		log.Printf("container %s: dry-run mode, skipping update", info.Name)
		result.Updated = true
		return result
	}

	if err := updateContainer(ctx, cli, runner, info, cfg); err != nil {
		result.Error = err
		cfg.failed.record(info, newDigest, result.Drift, err)
		log.Printf("container %s: error updating: %v", info.Name, err)
		return result
	}

	cfg.failed.forget(info.Name)
	result.Updated = true
	return result
}

func checkAndUpdateGit(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, cfg Config, result UpdateResult) UpdateResult {
	newSHA, err := checkGitUpdate(info)
	if err != nil {
		result.Error = err
		result.CheckFailed = true
		log.Printf("container %s: error checking git: %v", info.Name, err)
		return result
	}

	if newSHA == "" {
		log.Printf("container %s: git ref up-to-date", info.Name)
		return result
	}

	result.NewRef = newSHA
	log.Printf("container %s: git update detected (new SHA: %s)", info.Name, shortID(newSHA))

	if reason := preCheckRefuses(ctx, cli, info); reason != "" {
		result.Skipped = true
		result.SkipReason = reason
		log.Printf("container %s: pre-check failed, skipping update: %s", info.Name, reason)
		return result
	}

	if dryRun(cfg, info) {
		log.Printf("container %s: dry-run mode, skipping update", info.Name)
		result.Updated = true
		return result
	}

	if err := updateContainer(ctx, cli, runner, info, cfg); err != nil {
		result.Error = err
		log.Printf("container %s: error updating: %v", info.Name, err)
		return result
	}

	result.Updated = true
	return result
}

// checkAndUpdateBuild handles a build-mode container: a locally-built (compose
// `build:`) service whose local derived tag has no registry origin. It watches
// the service's BASE image and, when the base digest advances, rebuilds and
// recreates the service via docker compose. It never pulls the local derived
// tag.
func checkAndUpdateBuild(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, cfg Config, result UpdateResult, resolveAuth AuthResolver) UpdateResult {
	if info.BaseImage == "" {
		// Unresolvable base: skip without erroring the loop. listMonitoredContainers already logged once at resolution.
		result.Skipped = true
		result.SkipReason = "no base image to watch (set docker-updater.base-image or a parseable Dockerfile FROM)"
		log.Printf("container %s: build mode but no base image to watch; use docker-updater.base-image (skipping)", info.Name)
		return result
	}

	oldBase, newBase, verified, err := checkBuildUpdate(ctx, cli, info, resolveAuth)
	if err != nil {
		result.Error = err
		result.CheckFailed = true
		log.Printf("container %s: error checking base image: %v", info.Name, err)
		return result
	}

	result.OldRef = oldBase

	if newBase == "" {
		status := "base image up-to-date (digest match)"
		if verified {
			status = fmt.Sprintf("image up to date with base %s (base layers verified)", shortID(oldBase))
		}
		return cfg.failed.upToDate(ctx, cli, info, oldBase, status, result)
	}

	result.NewRef = newBase
	if verified {
		from := shortID(oldBase)
		if from == "" {
			from = "unknown"
		}
		log.Printf("container %s: image built from stale base; rebuilding (%s -> %s)", info.Name, from, shortID(newBase))
	} else {
		log.Printf("container %s: base image update detected (%s -> %s)", info.Name, shortID(oldBase), shortID(newBase))
	}

	if cfg.failed.hold(info, newBase, &result) {
		return result
	}

	if reason := preCheckRefuses(ctx, cli, info); reason != "" {
		result.Skipped = true
		result.SkipReason = reason
		log.Printf("container %s: pre-check failed, skipping rebuild: %s", info.Name, reason)
		return result
	}

	if dryRun(cfg, info) {
		// Dry-run must mutate nothing: no compose build, no recreate, and the recorded "built-from" base must not advance.
		log.Printf("container %s: dry-run mode, would rebuild service %s on new base %s (no changes made)", info.Name, info.ComposeService, shortID(newBase))
		result.Updated = true
		return result
	}

	changed, err := rebuildAndRecreate(ctx, cli, runner, info, newBase, verified)
	if err != nil {
		result.Error = err
		cfg.failed.record(info, newBase, result.Drift, err)
		log.Printf("container %s: error rebuilding: %v", info.Name, err)
		return result
	}

	cfg.failed.forget(info.Name)
	// A cache-hit rebuild (identical image ID) is not a churn-worthy update.
	result.Updated = true
	_ = changed
	return result
}

// preCheckRefuses asks the container's pre-update gate and returns why the
// update must wait, or "" to go ahead. A rolling update is never gated. A
// container that is not running is never asked: the gate protects work in
// flight, and a dead container has none. Asking it anyway held webhook-runner
// on a broken image for hours, because the gate's own hostname could not answer.
func preCheckRefuses(ctx context.Context, cli DockerClient, info ContainerInfo) string {
	if info.Rolling || (info.PreCheckURL == "" && info.PreCheckCommand == "") {
		return ""
	}
	if info.Force {
		log.Printf("container %s: force update, the pre-check is not asked", info.Name)
		return ""
	}
	if info.State != "" && info.State != "running" && info.State != "paused" {
		log.Printf("container %s is %s: nothing is in flight, so the pre-check is not asked", info.Name, info.State)
		return ""
	}
	if err := runPreCheck(ctx, cli, info); err != nil {
		return err.Error()
	}
	return ""
}

// dryRun reports whether an update to this container must stop short of the
// change. An operator's force update applies even in dry-run mode.
func dryRun(cfg Config, info ContainerInfo) bool {
	return cfg.DryRun && !info.Force
}

func updateContainer(ctx context.Context, cli DockerClient, runner composeRunner, info ContainerInfo, cfg Config) error {
	// Updating our own container can't be done inline -- stopping it would kill
	// this process before the replacement is created.
	if sameContainer(info.ID, cfg.SelfContainerID) {
		return selfUpdate(ctx, cli, info, info.Image)
	}
	// A clone of the running config keeps the drift, so a queued recreate goes through compose, even on a rolling or git-mode update.
	if info.ComposeRecreateQueued {
		return recreateViaCompose(ctx, cli, runner, info)
	}
	if info.Rolling {
		// Rolling updates start the replacement before draining the container, which compose cannot express.
		return rollingUpdateContainer(ctx, cli, info, info.Image)
	}
	// A compose-managed service is converged through compose so the compose file
	// stays authoritative.
	if info.Mode == UpdateModeImage && composeManaged(info) {
		return recreateViaCompose(ctx, cli, runner, info)
	}
	return recreateContainer(ctx, cli, info, info.Image)
}

// runLoop runs the main update loop until a signal is received. After every
// cycle it records results into the store so the dashboard reflects the
// updater's latest knowledge.
//
// trigger lets an external source (the GitHub webhook) request an immediate
// check between ticks. It may be nil, in which case only the interval drives
// checks.
//
// force carries container names from the dashboard's force-update button. The
// loop runs each between cycles, so a forced update never races a cycle. It
// may be nil.
func runLoop(ctx context.Context, cli DockerClient, cfg Config, sigCh <-chan os.Signal, resolveAuth AuthResolver, store *Store, trigger <-chan struct{}, force <-chan string) {
	log.Printf("starting docker-updater (interval=%s, label=%s, dry_run=%v)", cfg.Interval, cfg.Label, cfg.DryRun)

	cfg.failed = newFailedImages()

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	// runCheck runs one full cycle and records/notifies. Shared by the first
	// run, the interval tick, and the webhook trigger so all of them behave
	// identically.
	runCheck := func() {
		results := runUpdateCheck(ctx, cli, cfg, resolveAuth, store)
		store.Record(results, time.Now())
		reportStuck(store.Snapshot(), time.Now(), nil)
		sendWebhookNotifications(cfg, results)
	}

	// Run first check immediately.
	runCheck()

	for {
		select {
		case <-ticker.C:
			runCheck()
		case <-trigger:
			log.Print("webhook trigger received, running update check now")
			runCheck()
			// Realign the interval so the next scheduled check is a full interval after this.
			ticker.Reset(cfg.Interval)
		case name := <-force:
			log.Printf("force update requested for %s", name)
			results := runForceUpdate(ctx, cli, cfg, resolveAuth, store, name)
			store.RecordContainers(results)
			sendWebhookNotifications(cfg, results)
		case sig := <-sigCh:
			log.Printf("received signal %v, shutting down", sig)
			return
		}
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
