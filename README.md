# `arcxp-media` — Arc XP to WordPress VIP Media Migration CLI

Single static Go binary for migrating media from **Arc XP** to **WordPress VIP** — supporting both **single-site** WordPress and **WordPress Multisite** networks from one SQLite source of truth (`media.db`), with no `aria2c`, no DB shuttling, and no shell wrapper scripts.

> For step-by-step bulk runs, delta runs, `tmux` workflows, schema reference, and troubleshooting recipes, see **[docs/runbook.md](docs/runbook.md)**.

## Features

- **Single-site & Multisite out of the box:**
  - Leave `ARCXP_MEDIA_SITES_FILE` unset for **single-site** WordPress (`blog_id=1`, chunks named `chunk_0001.zip`, zip paths `uploads/<dest_rel>`).
  - Point `ARCXP_MEDIA_SITES_FILE` (or `--sites-file`) at a JSON site map for **WordPress Multisite** (shared photos downloaded **once** into `pool/`, packed per blog into `uploads/sites/<blog_id>/<dest_rel>`, chunks named `site02_<slug>_chunk_0001.zip`, with `--site` and `--batch` targeting).
- **WordPress is the source of truth:** seed idempotently from either a WordPress stub manifest (`--manifest stubs.ndjson.gz`) or directly from WordPress MySQL/MariaDB (`--from-mysql [--tunnel]` over an integrated SSH bastion dialer).
- **Single SQLite tracking database (`media.db`):** pure-Go SQLite (`modernc.org/sqlite`, WAL mode, zero CGo) with a 4-table schema (`assets`, `placements`, `chunks`, `asset_rewrites`) and automatic pre-seed/pre-normalize `VACUUM INTO` backups.
- **Native Go HTTP/2 worker pool:** parallel downloads (`--concurrency`, default `64`), persistent HTTP/2 connections, atomic `.part` -> rename writes with `Content-Length` verification, `os.Stat` skip-existing fast-path, `--rps` / `--max-mbps` throttling, shared adaptive `429`/`503` `Retry-After` backoff, and graceful Ctrl-C drain.
- **Deterministic VIP extension normalization (`normalize` + `export-rewrites`):** keeps `download` raw/verbatim so S3 ETags stay verifiable, then deterministically normalizes non-VIP image extensions (`.jfif`, `.tif`/`.tiff`, `.bmp`, `.heic`, malformed/missing extensions) to `.jpg` — lossless `os.Rename` when magic bytes are already JPEG, pure-Go transcode for TIFF/BMP/PNG/GIF/WebP (with white alpha compositing and TIFF EXIF orientation), optional external converter for HEIC (`heif-convert`/`magick`/`convert`/`ffmpeg`), leaving valid `.jpg`/`.jpeg`/`.png`/`.gif`/`.webp`/`.ico`/`.avif`/`.mp4` files untouched. Every rewrite is logged in `asset_rewrites` and exportable via `export-rewrites`.
- **Strict VIP compliance at pack time:** `pack` streams directly from `pool/` into store-only (`zip.Store`) zips with zero staging copies, validates VIP path/size/extension rules (`<= 255` chars, `<= max-file-mb`, no hidden segments, configurable allowlist), and exports rejected items via `--report-skipped <file.csv>`.
- **Rolling bounded-disk VIP uploads (`upload`) & sequential imports (`import`):** `upload` packs one zip at a time (bounded by `--size-mb` and/or `--max-files`, with optional `--max-chunks`, `--max-total-files`, and `--from-pool` for direct Media Hub uploads), runs `vip @<app> import media --force` under an exclusive `flock`, verifies `Status: COMPLETED` plus optional HTTP `HEAD` spot-checks (`--verify-url-base`), and deletes each local zip after confirmed import so disk usage never exceeds one chunk. `export-backfill` emits NDJSON[.gz] for WordPress stub cleanup.

## Install

Prebuilt static binaries (`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`) with SHA-256 verification are published automatically to GitHub Releases on every `v*` tag.

```bash
curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-media/main/install.sh | sh
```

### Pin a Version or Custom Directory

```bash
curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-media/main/install.sh | VERSION=v0.2.0 INSTALL_DIR="$HOME/.local/bin" sh
```

### Publishing a New Release

Tagging and pushing a semver tag triggers [.github/workflows/release.yml](.github/workflows/release.yml), which runs `go vet` + `go test -race`, builds all 4 static archives + `checksums.txt`, and publishes a GitHub Release:

```bash
git tag v0.2.0
git push origin v0.2.0
```

## Build from Source

```bash
# Local build
make build

# Static Linux amd64 binary (CGO_ENABLED=0, zero runtime dependencies)
make linux

# Run test suite with race detector
make test
```

## Quick Start

### Single-Site WordPress

```bash
# 1. Seed from a WordPress stub manifest (or --from-mysql [--tunnel])
arcxp-media seed --manifest stubs.ndjson.gz

# 2. Download pending assets in parallel into pool/
arcxp-media download --concurrency 64 --rps 150

# 2b. Verify pool integrity (fast random sample or full pool; modes: stat, hash, decode)
arcxp-media verify --mode hash --sample 5000 --report logs/verify-issues.csv

# 2c. Normalize non-VIP image extensions (.jfif, .tif, .bmp, .heic, malformed) to .jpg
arcxp-media normalize --dry-run --report logs/normalize-plan.csv
arcxp-media normalize --quarantine-dir pool-originals --report logs/normalize-applied.csv
arcxp-media export-rewrites --out logs/rewrites.ndjson.gz

# 3. Rolling bounded-disk upload (packs 1 zip at a time, uploads to VIP, deletes zip, repeats)
#    Smoke test 10 files in 1 zip first (add --from-pool if uploading directly from pool/ without seeded placements):
arcxp-media upload --app my-app.production --max-files 10 --max-chunks 1 --dry-run
arcxp-media upload --app my-app.production --size-mb 15360 --max-files 45000 --report-skipped logs/skipped.csv

#    Or run pack and import as two separate stages:
# arcxp-media pack --size-mb 15360 --report-skipped logs/skipped.csv
# arcxp-media import --app my-app.production --delete-after-import

# 4. Export imported placements for WP-CLI stub backfill
arcxp-media export-backfill --out logs/backfill.ndjson.gz

# 5. Check progress
arcxp-media status
```

### WordPress Multisite

Copy `.env.example` to `.env` and set `ARCXP_MEDIA_SITES_FILE` (for example, `examples/sites.mwn.json` or `examples/sites.multisite.sample.json`), or pass `--sites-file`:

```bash
# Inspect configured blogs and rollout batches
arcxp-media --sites-file examples/sites.mwn.json sites

# Run the full pipeline scoped to one rollout batch or site
export ARCXP_MEDIA_SITES_FILE=examples/sites.mwn.json
arcxp-media seed --manifest pilot-stubs.ndjson.gz --batch pilot
arcxp-media download --batch pilot --concurrency 64
arcxp-media pack --batch pilot --size-mb 15360 --report-skipped logs/skipped-pilot.csv
arcxp-media import --app my-app.production --batch pilot --delete-after-import
arcxp-media export-backfill --batch pilot --out logs/backfill-pilot.ndjson.gz
```

## Repository Layout

```text
arcxp-media/
├── main.go
├── cmd/                       # Cobra subcommands (seed, download, verify, normalize, export-rewrites, pack, import, upload, export-backfill, status, query, sites)
├── internal/
│   ├── config/                # ARCXP_MEDIA_* env loading & single-site/multisite registry
│   ├── store/                 # Pure-Go SQLite schema, WAL, backups, batch queries, asset_rewrites audit log
│   ├── source/                # NDJSON[.gz] manifest reader + SSH-tunneled MySQL stubs/map reader
│   ├── downloader/            # HTTP/2 parallel worker pool, rate limiters, adaptive Retry-After backoff
│   ├── verifier/              # Pool integrity verifier (stat, MD5/ETag hash, native pixel decode, safe requeue)
│   ├── normalizer/            # Deterministic VIP extension normalizer (magic-byte sniff, lossless rename, JPEG transcode)
│   ├── packer/                # VIP rule validator, store-only streaming zip packer, skipped CSV exporter
│   ├── importer/              # flock-guarded sequential `vip import media` runner + VIP-CLI 4.0.8 log parser
│   └── uploader/              # Rolling pack -> VIP upload -> optional HTTP verify -> cleanup orchestrator
├── examples/
│   ├── sites.multisite.sample.json
│   └── sites.mwn.json
├── docs/
│   └── runbook.md             # Full operator runbook & troubleshooting guide
├── .env.example
└── Makefile
```
