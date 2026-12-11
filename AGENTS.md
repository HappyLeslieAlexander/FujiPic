# AGENTS.md

## Current state

FujiPic is implemented as a Go 1.27 single-binary service. There is no Node/JS build step and no external queue or cache.

Optional extended-format support uses a network-disabled Python/native-decoder container over a Unix socket (`converter/`, `internal/media`, `docs/MEDIA.md`). Durable preview jobs and reservations live in SQLite; the Go web process must never load these complex decoders or execute uploaded SVG documents.

- `cmd/fujipic` — `serve`, `backup`, `admin create`, `admin reset-password`, `version`
- `internal/` — config, db, store, auth, storage, bucket, secrets, imagefile, upload, cdn, worker, server
- `web/` — embedded `html/template` pages and static CSS/JS
- `migrations/` — embedded SQL migrations
- `deploy/` — Dockerfile, production Compose, Caddyfile
- `docs/DEPLOYMENT.md`, `scripts/verify-cdn.sh` — Docker/Cloudflare setup and acceptance

## Verified commands

Run from the repository root with Go 1.27.4+ (standard-library security fixes):

```bash
go build ./...
go test ./...
go test -race ./...
go vet ./...
gofmt -l cmd internal migrations web   # must be empty
```

For frontend, converter server, or CDN script changes, run the relevant checks from the repository root:

```bash
node --check web/static/app.js
node --test scripts/test-app-js.mjs
python3 -B scripts/test-browser.py  # requires Chrome/Chromium; set CHROME_BIN if needed
PYTHONPATH=converter python3 -B -m unittest -v test_server
bash -n scripts/verify-cdn.sh       # syntax only; does not verify a live CDN
```

Native decoder tests run inside the network-disabled converter image. See `.github/workflows/ci.yml` for the read-only mount and invocation.

Make targets:

```bash
make build    # CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/fujipic ./cmd/fujipic
make test
make race
make vet
make fmt
make backup
```

For example, `DATABASE_PATH=./data/fujipic.db fujipic backup -out ./backup/manual.db` selects the source database by environment variable and the destination by flag. There is no `--db` flag.

## Local run

Memory storage (no S3, data lost on restart):

```bash
APP_ENV=development \
APP_BASE_URL=http://localhost:8080 \
PUBLIC_BASE_URL=http://localhost:8080 \
DATABASE_PATH=./data/fujipic.db \
TMP_DIR=./data/tmp \
STORAGE_DRIVER=memory \
ALLOW_OPEN_REGISTRATION=true \
BOOTSTRAP_ADMIN_EMAIL=admin@example.com \
BOOTSTRAP_ADMIN_PASSWORD=admin-password-123 \
go run ./cmd/fujipic serve
```

There is no local S3 emulator. Use `STORAGE_DRIVER=memory` for local UI/API work, `deploy/compose.media-test.yml` for disposable media integration tests, or a real AWS S3 / OCI Object Storage test bucket. Docker is not available in every environment; do not claim the production Compose or cloud-bucket path is verified unless it was actually run.

## Conventions

- Keep SQL in `internal/store`; keep HTTP handlers in `internal/server`.
- Use `storage.Store` for object access; never let the CDN or clients reach the bucket directly.
- Storage buckets are a global admin-managed pool. Resolve image objects through `internal/bucket`; `bkt_default` is the environment-configured bucket, and legacy empty IDs also resolve to it. Uploads select the highest-priority enabled bucket with free capacity. Custom bucket credentials must stay encrypted at rest.
- New migrations go in `migrations/NNNN_*.sql`; the runner records versions after `0001`.
- API errors use `{"error":{"code","message"}}`; image origin responses must stay cacheable and cookie-free.
- Do not commit `.env`, `data/`, `backup/`, or real credentials.
- Tests use `httptest`, temp SQLite, and the in-memory storage driver. Add a test with each behavior change.
