# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Vault is a permanent, deduplicated storage layer for the Webtor platform (distributed torrent streaming). It exposes HTTP APIs to queue, store, and serve files, backed by PostgreSQL and S3-compatible object storage. Background workers process store/delete jobs asynchronously. NATS is used for inter-service event publishing.

## Build & Run

```bash
# Build (generates Swagger docs + compiles binary)
make build

# Run locally (requires PG, S3, and optionally NATS)
./vault serve

# Generate Swagger docs only
swag init -g services/web.go --instanceName vault
```

Tests: `go test ./...`. The claim, shutdown, store and orphan-sweep tests need a throwaway Postgres in `VAULT_TEST_PG_DSN` and skip without it (see `services/worker_claim_test.go`).

## Architecture

**Entry point:** `main.go` → `configure.go` → `serve.go`

The `serve` command initializes all components in order: PG connection → migrations → probe/pprof → S3 client → torrent-store client → Web server → `~v` mod (only with `MOD_PORT`) → REST API client → NATS → Worker → EventHandler. All implement `cs.Servable` and are managed by `common-services.Serve`.

**`services/` package — all core logic lives here:**

| File | Role |
|------|------|
| `web.go` | Gin HTTP server, routing, Swagger UI, error-to-status-code mapping |
| `resource.go` | PUT/GET/DELETE `/resource/{id}` handlers — queue storage or deletion (202 Accepted); `GET /resource/{id}/files` — a stored resource's uids and files, for the seeder after an upload's directory is evicted |
| `webseed.go` | GET/HEAD `/webseed/{id}/{path}` — resolves `(id, path)` → S3 object hash; HEAD calls S3 directly, GET redirects to `${S3_CACHE_URL}/{hash}` if configured (single-tenant — bucket fixed in s3-cache config), else returns a presigned S3 URL; a resource queued for deletion, deleting or delete_error answers 404 (deletionPending, shared with the ~v mod); the root answers 200 only to a stored resource, and its 404 carries `X-Vault-Partial: 1` when the resource is in Vault, not being deleted and not wholly stored (some files may be: ask for the file); counted in vault_webseed_requests_total{method,outcome} |
| `mod.go` | thp's `~v` mod on `MOD_PORT` (net/http, one handler): decides for a link's or a torrent's file per id — class (an upload or anything else: 404 class), resource and deletion window, stored files, torrent-store verdict (a link: `Files`, 1 s; a torrent: `Pull`, which derives the payload fingerprint, within the load's 3 s) — cached by lazymap, a cache per class so slow torrent Pulls never queue a link's decision (30 s, errors 5 s, 10 loads of a class at once), at most 2 loads hold PG connections at once (the slot covers the PG reads, not the store's verdict); 302 to the copy, 302 to `X-Source-Url`; the decision keeps path → object hash, and in presigned mode a GET's address is signed per request, for that file only (as /webseed); a failure is a 424 verdict for a link and a 302 to `X-Source-Url` (the seeder) for a torrent; vault_mod_total{class,outcome}, vault_mod_seconds{class,outcome} |
| `torrent_store.go` | gRPC client of torrent-store (copy of rest-api's), `Files` (links) and `Pull` (torrents) for the `~v` mod |
| `pg_pool_metrics.go` | vault_pg_pool_{total,idle}_conns and vault_pg_pool_{hits,misses,timeouts}_total from go-pg PoolStats on scrape |
| `models.go` | Data models (`Resource`, `File`, `ResourceFile`, `OperationLog`) and go-pg DB helpers |
| `worker.go` | Background job processor — polls DB every 5s, downloads from REST API, multipart-uploads to S3, publishes NATS events |
| `api.go` | Client for Webtor's external REST API with JWT auth — fetches torrent content lists, a link's source (`LinkSource`, whether it may resume) and downloads file ranges |
| `event_handler.go` | JetStream pull subscriber on `resource.banned` (published by abuse-store on illegal-content reports) — funnels banned infohashes into `ResourceQueueForDeletion` so the worker tears them down. Skipped when NATS or PG is not configured |

**Key design patterns:**
- All store/delete operations are **asynchronous** — API returns 202, worker processes later
- **Deduplication** via content-hash-based `File` records shared across `Resource`s
- Worker uses **`FOR UPDATE SKIP LOCKED`** for safe concurrent job claiming
- A job cut short by shutdown is **not** a failure: it stays `storing`, `Close` clears the lease (keeping `claimed_by` as the last holder) and another pod resumes it at once
- Resource status lifecycle: `queued_for_storing` → `storing` → `stored` (or `store_error`), `queued_for_deletion` → `deleting` → (deleted or `delete_error`)
- Error wrapping with `pkg/errors` throughout worker code

**Orphans and resumable uploads.** A `file` row is linked to its resource (`resource_file`) only when its upload completes, so a store that failed or was cut short leaves its row unlinked, `storing`, with the `upload_id` its retry resumes from. Two sweeps remove unlinked rows and their S3 objects/uploads: `sweepOrphanFiles` after every `handleDelete` (rows idle over the 2-minute lease) and the `vault gc` CronJob (`--gc-grace-period`, 4 h in prod). Both skip a resumable upload — `storing`, non-empty `upload_id`, touched within `resumableUploadWindow` (7 days) — through one predicate, `notResumable`, which the `vault_orphan_*` metrics share. Before, they aborted it and the retry re-uploaded from byte 0 (2026-11-16: 57 files, ~645 GB in 12 h). The 7 days match the pledge's contract window (web-ui reaps an unfinished pledge 7 days after funding). The cost: a resource deleted mid-upload leaves its partial upload in S3 for 7 days after the row's last activity, until the next sweep or the daily gc run aborts it, whether or not the bucket has a lifecycle rule. A completed but unlinked object (a crash or lease loss between `CompleteMultipartUpload` and the link transaction, or a short object) still has its `upload_id` and is kept the same way, at full size. Stored-but-unlinked rows, `storing` rows without an upload, `deleting` rows and uploads idle past the window are swept as before.

**Links** (resource ids of the link class `a71016d62482…`, `services/links`): no `.torrent` check, like uploads; the object key is `sha256("link\0" ‖ id ‖ "\0" ‖ path)` instead of the edge hash, so a link's copy is never shared with another id and never linked to another id's stored file. Torrents and uploads keep the edge hash (owner's decision 06.11). verify-existing skips them; vault_link_resources_total{status} counts them on each metrics refresh.

**Links resume only when pinned to one version** (owner's decision 11.12). A broken download normally resumes with a Range request from the stored offset, and a torrent's piece hashes check the join; a link has none. So `handleStore` reads the link from rest-api's `GET /resource/<id>` (`Api.LinkSource`: `link.kind`, `link.strong`) and resumes only when `linkResumable`: kind `direct` (Last-Modified or a strong ETag pins it) or a strong ETag. A clip without a strong ETag may answer the Range request from another encode, so it never resumes: an upload left by an earlier attempt (a retry, a pod restart) is aborted and the file starts over from byte 0 in a new upload, and a break mid-file starts it over the same way (`startOverError`, after the part uploads in flight finish) up to 3 times with the reconnects' backoff, then the store fails. Vault never joins two of its own reads; that one read is one version is not Vault's to guarantee (thp's retry transport may resume an upstream inside it, and link-seeder builds it from 4 MiB chunks: link-seeder's edge check against the link's `fp` keeps it to one version). A failed lookup, an answer without `link` or a kind this code does not know is not resumed either (logged as a warning). Each file stored without resume logs `link not pinned to a version: storing without resume` with id, path, kind, strong; there is no metric (the worker has no counters). Torrents, uploads and pinned links resume as before. Rollout: Vault before web-ui, which refuses to copy such a clip until then.

## Database

PostgreSQL with auto-migrations via `go-pg/migrations`. Migration files in `migrations/` (10 migrations).

Core tables: `resource` (status, sizes, timestamps, pledgers' `uids`, `low_priority`), `file` (hash-based PK, dedup), `resource_file` (junction with path), `log` (operation audit trail).

## Configuration

All config via CLI flags or environment variables (urfave/cli). Key groups:

- **Web:** `WEB_HOST`, `WEB_PORT` (default 8080), `S3_CACHE_URL` (when set, `/webseed` GET redirects through s3-cache instead of presigned S3; empty = legacy presigned path, rollback is a single env unset)
- **PostgreSQL:** `PG_HOST`, `PG_PORT`, `PG_USER`, `PG_PASSWORD`, `PG_DB`
- **S3:** `S3_ENDPOINT`/`AWS_ENDPOINT`, `S3_REGION`, `S3_BUCKET`, `S3_ACCESS_KEY`/`AWS_ACCESS_KEY_ID`, `S3_SECRET_KEY`/`AWS_SECRET_ACCESS_KEY`
- **Worker:** `WORKERS` (default 10), `FRESH_WORKERS` (default 0: extra claim loops, lease owner `<host>#f<i>`, that take only new work — queued rows and first attempts a fresh loop was running when its pod stopped — so a new pledge does not wait behind retries), `LOW_PRIORITY_MAX` (default 6, at least 1: transfers with `resource.low_priority` running at once over all pods, in general loops only; until its first whole file such a transfer waits 5 minutes for the edges instead of 20, and it reconnects a broken download once instead of 3 times), `AWS_UPLOAD_CONCURRENCY` (default 1), `AWS_UPLOAD_PART_SIZE` (default 50MB), `RESOURCE_ID` (debug single resource)
- **Mod:** `MOD_PORT` (default 0: off) — the listener of thp's `~v` mod. Not `VAULT_MOD_PORT`: a Service named `vault-mod` sets that one to `tcp://…`
- **torrent-store:** `TORRENT_STORE_SERVICE_HOST`, `TORRENT_STORE_SERVICE_PORT` (default 50051) — the verdict of the `~v` mod; unset, the mod passes every link and torrent to its source
- **REST API:** `REST_API_SERVICE_HOST`, `REST_API_SERVICE_PORT`, `REST_API_SECURE`, `WEBTOR_API_KEY`, `WEBTOR_API_SECRET`
- **NATS/Probe/Pprof:** registered via `common-services`

## Dependencies

- **HTTP:** `gin-gonic/gin` with `swaggo/gin-swagger`
- **DB:** `go-pg/pg/v10` ORM
- **S3:** `aws/aws-sdk-go`
- **Messaging:** `nats-io/nats.go`
- **Shared infra:** `webtor-io/common-services` (PG, S3, NATS, probe, pprof flag registration and initialization)
- **Logging:** `sirupsen/logrus`
- **Errors:** `pkg/errors`

## Deployment

Docker multi-stage build (Alpine). Published to GHCR via GitHub Actions on push to `main` or version tags (`v*`). Helm chart symlinked at `chart/`.
