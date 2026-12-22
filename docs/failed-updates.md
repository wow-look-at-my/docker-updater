# Failed updates

An update fails when the replacement does not start or does not pass its health gate. The updater then restores the image that ran before.

## Rollback of a compose service

1. The service's tag is pointed back at the previous image.
2. `docker compose up -d --no-deps --pull never <service>` recreates the service. `--pull never` matters: with `pull_policy: always` in the file, a plain `up` fetches the failed image again and moves the tag back onto it.
3. The updater inspects the container. It must run the previous image ID and pass the same health gate as an update. Compose's exit code is not proof.
4. If compose did not get there, the updater creates the container again from the config it had before the update, volumes included. This path does not read the compose file. Until that container exists, the failed one is kept, so the service never disappears from the updater.

A rebuild in build mode rolls back the same way. A container without a compose file is restored from its saved config, and gets the same check.

The error says `rolled back to previous image` only after step 3 passed. Otherwise it says `ROLLBACK FAILED` with the reason from each path.

## The hold

After a rollback the failed image is still the newest one. The updater does not try it again until one of these happens:

- the registry serves a newer image,
- the compose file changes,
- an operator presses "force update" or queues a recreate,
- the container goes down, so that a new attempt costs nothing.

The dashboard shows the failure for as long as the hold lasts. The outbound webhook gets it once.

An update that failed before it touched the container is not held. A rolling update is not held either, because its failure leaves the running container alone.

The hold is in memory. A restarted updater tries the failed image once more, and rolls back once more.

## When the rollback fails too

A container left on the failed image matches the registry. The updater reports an error for it, not "up to date", until it passes its health gate.
