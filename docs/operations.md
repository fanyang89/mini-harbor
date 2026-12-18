# Operations

[Home](../README.md) · [Configuration](configuration.md)

## Stop or update

Run these commands from the repository root:

```bash
# Stop the stack, keeping its data volumes.
docker compose down

# Update the configuration and pull published images.
git pull --ff-only
docker compose pull
docker compose up -d --no-build
```

Back up the persistent volumes before updating. Avoid `docker compose down -v` unless you intend to delete the registry, cache, and metadata volumes.

`latest` follows tested builds of `main`. Pin `MINI_HARBOR_IMAGE` to `ghcr.io/fanyang89/mini-harbor:sha-<full-commit-sha>` or a digest when you need a fixed application version. Update that value when upgrading. If you build from source, use `MINI_HARBOR_IMAGE=mini-harbor:local docker compose up -d --build` instead of pulling the application image.

## Backups

Preserve `registry-data`, `registry-proxy-data`, `mini-harbor-data`, and `rqlite-data`, together with your configuration. Use a consistent backup or storage snapshot; stop writers and the database while taking an offline backup. Verify that the backup can be restored before destructive maintenance. For online database backups, use the rqlite backup API: https://rqlite.io/docs/guides/backup/

## Migrate legacy SQLite organizations

The rqlite revision replaces the embedded SQLite/Ent organization store.
`DATABASE_PATH` is no longer used. Import existing organizations with
the standalone `mini-harbor-migrate` executable (`cmd/migrate`). It is included
in the application image and does not require Python or a SQLite CLI. The pure-Go
SQLite driver is linked only into the migration executable, not the web server.
The importer preserves names, descriptions, and timestamp instants at nanosecond
precision. It reads the source without SQL writes and retains the original file.
Only organization metadata is imported; registry images and usage files stay in
their existing volumes.

For the default local Docker Compose deployment:

1. Stop the **old** web service before replacing its container. Copy the entire
   metadata directory, including any `mini-harbor.db-wal` and `-shm` companions.
   Do not copy only the main database while WAL data may exist. Keep organization
   management writes paused until verification finishes.

   ```sh
   docker compose stop web
   mkdir -p data/legacy-sqlite
   docker compose cp web:/var/lib/mini-harbor/. ./data/legacy-sqlite/
   ```

   For a customized old `DATABASE_PATH`, copy that database and its companions
   instead. A consistent SQLite backup is also accepted. A live source is read
   as one snapshot including committed WAL records, but later source writes are
   not replicated: stop the old writer before the final import.

2. With the updated checkout, build the image containing the migrator and start
   rqlite. The migrator initializes a fresh target during import; the web service
   can remain stopped throughout migration.

   ```sh
   docker compose build web
   docker compose up -d rqlite
   ```

3. Preview the source/target comparison, then import:

   ```sh
   docker compose run --rm --no-deps \
     -v "$PWD/data/legacy-sqlite:/legacy:ro" \
     --entrypoint mini-harbor-migrate web \
     --source /legacy/mini-harbor.db --dry-run

   docker compose run --rm --no-deps \
     -v "$PWD/data/legacy-sqlite:/legacy:ro" \
     --entrypoint mini-harbor-migrate web \
     --source /legacy/mini-harbor.db
   ```

   For an existing rqlite cluster, use comma-separated node URLs, or set
   `RQLITE_URLS`. All URLs must belong to the same cluster. No
   authentication credentials are configured by this tool.

4. After the JSON report contains `"verified": true`, resume the web service.
   Check the organization list in the UI and retain the source backup.

   ```sh
   docker compose up -d rqlite web
   ```

For host-side use, build the independent entry point and specify reachable node
URLs (the standard Compose configuration does not publish rqlite's port):

```sh
mkdir -p data
CGO_ENABLED=0 go build -o ./data/mini-harbor-migrate ./cmd/migrate
./data/mini-harbor-migrate --source /path/to/mini-harbor.db \
  --rqlite-urls http://node1:4001,http://node2:4001,http://node3:4001 --dry-run
```

The preview reports `source`, `new`, `identical`, `conflicts`, and whether the
target needs schema initialization (`initialize`). Import uses one data
transaction: identical rows are accepted, unrelated target rows are preserved,
and same-name rows with different content cause failure without overwriting
them. A transaction-level guard also rejects conflicts introduced after preview.
There is no force/overwrite option. Fix the source or reconcile the target
deliberately before retrying.

If the write response is lost, the tool does **not** resend it. Run `--dry-run`
again: an already-committed import will report identical rows, and rerunning the
import is safe when those rows still match. A successful import is followed by
a linearizable read-back comparison of all source records. Dry runs issue no
target writes, including on a fresh database. A real import initializes a fresh
target using the application's versioned migrations before writing records.
Existing targets must have a supported schema version. `--timeout` bounds the
whole operation (default `2m`). Exit code 0 means success, 1 means migration
failure, and 2 means invalid arguments. The source is never deleted.

An API error saying the write outcome is unknown means the request may have
committed. Reload the organization before deciding whether to retry. Metadata
failover does not provide HA for registry storage or gateway caches.

## Web replicas and legacy usage migration

Web replicas share organization metadata, usage timestamps and cleanup plans in
rqlite. They need no data volume. Configure `REGISTRY_URL` with a reachable
Registry service, not a loopback address. OIDC replicas must use the same
`OIDC_SESSION_SECRET`; sessions and login flow state are encrypted cookies.
Registry uploads and gateway proxy caches still require their own storage design.

Web handles SIGTERM by draining active requests for up to 25 seconds. On
Kubernetes, allow endpoint removal to propagate before SIGTERM (the nuke deployment
uses a ten-second `preStop` delay and 45-second termination grace period). Spread
replicas across nodes and keep at least two available during voluntary maintenance.
This handles graceful Pod replacement, not lossless requests during an abrupt
node or network failure.

Stop the old Gateway before freezing its `image-usage` directory. Preserve a
complete backup, then use the new image's independent migrator:

```sh
mini-harbor-migrate --usage-source /legacy/image-usage --dry-run
mini-harbor-migrate --usage-source /legacy/image-usage --timeout 10m
```

Usage dry-run validates source files and target connectivity without schema or
data writes. Import initializes/upgrades the schema, writes batches of 200 records,
and verifies that every target timestamp is at least as new as its source. It
never decreases a timestamp. An interrupted import can be resumed; batches already
committed remain. Keep Gateway and Web on the same new revision and rqlite cluster.
Older binaries may reject the upgraded schema on restart; rollback must preserve
new metadata and usage rather than simply restoring an old image.

Cleanup plans are atomically claimed, with at most one cleanup execution running
across all replicas. Completed results can be read from another replica. Running
claims never expire automatically because a database lease cannot fence Registry
deletions. If a worker crashes or its result write has an unknown outcome, inspect
`cleanup_plans`, stop the owning worker, reconcile partial Registry deletions, and
only then explicitly mark the abandoned plan completed. Never release a claim
while its worker might still run. Normal browser disconnects still persist the
execution result using a bounded independent context.

## Registry garbage collection

Deleting a tag only removes that reference. Deleting by digest removes the manifest and all tags that reference it. Unreferenced blobs remain on disk until Registry garbage collection runs.

Confirm that a recent, restorable backup or storage snapshot exists before continuing. Stop all registry writers and run Distribution garbage collection against the registry's storage volume during a maintenance window. Start with a dry run and review its output before deleting blobs.

Do not use `--delete-untagged`. Digest-only manifests, multi-architecture child manifests, and OCI artifacts may rely on untagged manifests. Ensure garbage collection has finished before allowing writes again.

### Web console

GC is opt-in. Use one rqlite database per storage backend and restrict database
access to trusted services. Registry workers trust the queue in rqlite.
All Registry processes writing to that storage must use the bundled build
with `MINI_HARBOR_GC_RQLITE_URLS` pointing to Web's rqlite cluster. This
disables descriptor caching and adds database writes to each mutating
Registry request. Do not enable it on pull-through caches.

Roll out Registry first. Verify that no legacy writers remain, then set
`REGISTRY_GC_REPLICAS` on Web to the number of Registry processes. Require
OIDC and set `OIDC_ALLOWED_GROUPS` to trusted operators. Rotate the session
secret if previously authenticated users should lose access. Heartbeats
cannot detect uninstrumented writers. Avoid rollouts, direct storage writes
and manual GC during a job. Pause push pipelines, including multipart uploads,
and verify a recent backup before execution.

For single-Registry Compose with OIDC configured, run
`docker compose -f compose.yml -f compose.gc.yml up -d --build` and keep using
both files. This replaces `registry:3` with the bundled binary, retaining the
data volume and its root ownership.

1. Sign in and open **Reclaim storage** from the drive icon beside Refresh
   or from stale-image cleanup results. Select **Preview GC**. This online
   scan sums unique candidate blob sizes. Replication, allocation and
   versioning can affect physical savings.
2. Review the latest successful preview within 15 minutes. Confirm the backup,
   type `GC` and select **Run GC**. One worker blocks new mutations on all
   participating replicas (HTTP 503) and waits up to two minutes for active
   writes. Reads remain available. The worker repeats the scan and aborts
   before deletion if candidate digests or sizes differ. Untagged manifests
   are preserved.
3. Close and reopen the dialog for progress and the last 20 jobs. Expand
   a row for phase history and the job ID. Check Registry logs for details.
   A failed sweep can leave partial deletions. Preview again before retrying.
   Recording completion or failure restores writes atomically.

If rqlite is unreachable, new mutations fail closed. A worker crash or an
uncertain final write can leave a job `running` and writes blocked. Never
expire that lock based on time or a missed heartbeat. Stop the owning
process, verify no sweep or outstanding write can still reach storage, and
reconcile the job and any stale `registry_gc_writers` entries before marking
the job failed in both `registry_gc_jobs.state` and the JSON `payload`
(`phase`, `finished`, `events`). Do not disable the guard or restore an old
database while a worker may be active.

## Metrics

The gateway exposes Prometheus metrics at http://localhost:5000/metrics. The endpoint is unauthenticated, so protect it at the network layer when source metadata is sensitive. It includes Go and process metrics plus:

| Metric | Description |
| --- | --- |
| `mini_harbor_registry_requests_total` | Requests by route, prefix, method, and status |
| `mini_harbor_registry_request_duration_seconds` | Request duration histogram |
| `mini_harbor_registry_requests_in_flight` | Current requests by route and prefix |
| `mini_harbor_registry_proxy_fallbacks_total` | Source fallbacks by reason |
| `mini_harbor_registry_proxy_backend_up` | Local proxy backend process state |
| `mini_harbor_registry_proxy_source_info` | Configured proxy source metadata |

For observed CPU and memory consumption, see [resource usage](resource-usage.md).
