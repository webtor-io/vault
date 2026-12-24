# Vault

Permanent, deduplicated storage layer for Webtor.

## Quick start

Build (generates Swagger and binary):

```bash
make build
```

Run (env example):

```bash
WEB_PORT=8080 \
PG_HOST=127.0.0.1 PG_PORT=5432 PG_USER=postgres PG_PASSWORD=postgres PG_DB=vault \
S3_ENDPOINT=http://127.0.0.1:9000 S3_REGION=us-east-1 S3_BUCKET=vault S3_ACCESS_KEY=minio S3_SECRET_KEY=miniosecret \
./vault serve
```

Swagger UI: http://localhost:8080/swagger/index.html

## Configuration

- Web: `WEB_HOST` (default: empty), `WEB_PORT` (default: 8080)
- Postgres: `PG_HOST`, `PG_PORT`, `PG_USER`, `PG_PASSWORD`, `PG_DB`
- S3: `S3_ENDPOINT`, `S3_REGION`, `S3_BUCKET`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`
- Mod: `MOD_PORT` (default 0: off) — the listener of thp's `~v` mod. Not `VAULT_MOD_PORT`: a Service named `vault-mod` sets that one to `tcp://…`
- torrent-store: `TORRENT_STORE_SERVICE_HOST`, `TORRENT_STORE_SERVICE_PORT` (default 50051) — the verdict of the `~v` mod; unset, the mod passes every link and torrent to its source

More flags (health/pprof/metrics, etc.) are provided by common-services.

## Links and resume

A broken download resumes from the stored offset. A link resource (id `a71016d62482…`) resumes only when rest-api's `GET /resource/{id}` tells a source pinned to one version (`link.kind` `direct`, or `link.strong`). Otherwise — a clip without a strong ETag, or a failed lookup — every break and every retry starts the file over from byte 0 in a new upload (up to 3 starts over per attempt), so Vault never joins two of its own reads. One read is not proof of one version: below Vault, thp may resume a broken upstream inside it and link-seeder builds it from 4 MiB chunks of the source, and keeping those to one version is link-seeder's (its edge check against the link's `fp`).

## API (short)

- PUT `/resource/{id}` — queue store, returns 202 with resource. `"low_priority": true` in the body marks a new resource as a free copy: at most `LOW_PRIORITY_MAX` (default 6) such transfers run at once, never in the `FRESH_WORKERS` loops. On an existing resource a request without it raises the priority and one with it leaves the priority as it is, unless the resource is being deleted
- PUT `/resource/{id}/uids` — replace the pledgers' uids, status unchanged; 404 when missing
- GET `/resource/{id}` — fetch resource or 404
- GET `/resource/{id}/files` — a stored resource's pledgers' uids and stored files (path, size), one per path; 404 unless stored
- DELETE `/resource/{id}` — queue delete or cancel queued store
- GET/HEAD `/webseed/{id}/{path}` — serve stored file with Range support
- `MOD_PORT`, any path — thp's `~v` mod (GET/HEAD with thp's `X-Source-Url`, `X-Info-Hash`, `X-Path`): 302 to a link's or a torrent's stored copy, 302 to `X-Source-Url` to pass to the source, 424 `X-Link-Error: verdict` on a link's failure (a torrent's failure is a 302 to `X-Source-Url`: its seeder serves it); `X-Vault-Mod` names the outcome, `vault_mod_total` its class too. Not gin: the work port's API is not reachable through thp

## License

See LICENSE.
