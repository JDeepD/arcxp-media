# `arcxp-media` Operator Runbook

Complete operational guide for running initial bulk media migrations and delta runs from **Arc XP** to **WordPress VIP** using `arcxp-media`.

---

## 1. Pipeline Overview

Every bulk run and delta run follows the same idempotent pipeline on one migration box (e.g. `vip-migration.rt.gw`):

```text
WordPress stubs (manifest or MySQL)
        │
        ▼
  1. seed             Upserts `assets` + `placements` into media.db (auto-backs up DB first)
        │
        ▼
  2. download         Parallel HTTP/2 worker pool fetches pending unique assets into pool/
        │
        ▼
  3. pack             Streams pool/ into VIP-compliant store-only zips in output_zips/
        │
        ▼
  4. import           Sequentially runs `vip @<app> import media` under an exclusive flock
        │
        ▼
  5. export-backfill  Streams imported (blog_id, wp_post_id, remote_id, file_size) NDJSON.gz
```

**Core invariants:**
- `media.db` stays on the migration box — no SQLite file shuttling between servers.
- `seed` is idempotent: overlapping date windows or re-exported manifests never duplicate rows or reset `completed` assets / `zip_chunk` assignments.
- `download` processes only `pending` assets by default (never use `--force` on a delta run). Shared assets across multisite blogs are downloaded **once** into `pool/`.
- `pack` packs only `completed` assets whose placement has `zip_chunk IS NULL`. Chunk numbering resumes monotonically (`0001 -> 0002 -> ...`) even after `--delete-after-import` removes older `.zip` files.
- `import` enforces a single-process `flock` (`logs/import.lock`) matching WordPress VIP's one-media-import-at-a-time limit.

---

## 2. Workspace Setup (on `vip-migration.rt.gw`)

```text
/root/workspaces/<project>/
├── bin/arcxp-media               # static Linux amd64 binary (`make linux`)
├── .env                          # project defaults (copied from .env.example)
├── sites.json                    # optional multisite config (omit for single-site)
├── media.db                      # SQLite tracking database (source of truth)
├── backups/                      # automatic pre-seed SQLite snapshots
├── pool/                         # canonical binaries (1 copy per unique asset)
│   └── <org>/<ARC_ID>.jpg
├── output_zips/                  # sealed VIP zip chunks
└── logs/                         # per-attempt VIP import logs + import.lock
```

1. Cross-compile locally and copy the binary:
   ```bash
   make linux
   scp bin/arcxp-media-linux-amd64 root@vip-migration.rt.gw:/root/workspaces/<project>/bin/arcxp-media
   ```
2. Copy `.env.example` to `.env` on the server and set:
   - `ARCXP_MEDIA_VIP_APP=<app>.production` (or `<app>.preprod`)
   - `ARCXP_MEDIA_IMAGE_CDN=https://cloudfront-us-east-1.images.arcpublishing.com`
   - For multisite: `ARCXP_MEDIA_SITES_FILE=sites.json`
   - If seeding directly from staging MariaDB: `ARCXP_MEDIA_MYSQL_DSN` and `ARCXP_MEDIA_SSH_*`
3. Verify VIP CLI authentication (`vip whoami`) and site registry (`./bin/arcxp-media sites`).

---

## 3. Single-Site vs. Multisite Configuration

### Single-Site WordPress
Leave `ARCXP_MEDIA_SITES_FILE` unset:
- Uses `blog_id=1`, `slug="main"`.
- Zip entry paths: `uploads/<dest_rel>` (e.g. `uploads/myorg/ABC123.jpg`).
- Archive names: `chunk_0001.zip`, `chunk_0002.zip`, ...

### WordPress Multisite
Create `sites.json` (see `examples/sites.multisite.sample.json` or `examples/sites.mwn.json`):
```json
[
  { "blog_id": 1, "slug": "root",  "name": "Flagship Site", "prod_domain": "www.example.com",   "batch": "batch1" },
  { "blog_id": 2, "slug": "pilot", "name": "Pilot Edition", "prod_domain": "pilot.example.com", "batch": "pilot" }
]
```
- Blog 1 zip entry paths: `uploads/<pool_rel>`
- Blog N > 1 zip entry paths: `uploads/sites/<N>/<pool_rel>`
- Archive names: `site01_root_chunk_0001.zip`, `site02_pilot_chunk_0001.zip`, ...
- Target any subset across every command with `--site <slug|id,...>` or `--batch <batch-name>`.

---

## 4. Initial Bulk Migration

Run long-running commands inside `tmux` so SSH disconnects never interrupt them:

```bash
tmux new -s media
cd /root/workspaces/<project>
```

### Step 1: Seed from WordPress

**Option A — Manifest NDJSON (works on both staging and WordPress VIP):**
```bash
./bin/arcxp-media seed --manifest stubs.ndjson.gz
# Multisite batch example:
./bin/arcxp-media seed --manifest stubs.ndjson.gz --batch pilot
```

Expected NDJSON line schema:
```json
{"remote_id":"5HBP4NN5XJFOLDQW5RXSWODYOA","blog_id":2,"wp_post_id":12345,"attached_file":"myorg/5HBP4NN5XJFOLDQW5RXSWODYOA.jpg","mime_type":"image/jpeg","rmt_modified":"2025-11-20T12:00:00Z"}
```
- Single-site manifests may omit `blog_id` and `site_slug` (defaults to `blog_id=1, slug="main"`).
- `url` is optional (rebuilt from `ARCXP_MEDIA_IMAGE_CDN` + `attached_file`).
- `dest_rel` is optional (derived as `<attached_file>` for Blog 1 and `sites/<blog_id>/<attached_file>` for Blog 2+).
- `source_type` defaults to `photo` (supports `avatar`, `resizer`, `video_thumb`, `mp4`, etc.).

**Option B — Direct MySQL/MariaDB over SSH tunnel:**
```bash
# Default mode reads WordPress attachment stubs (wp_<id>_posts + _arc_media_stub='1'):
./bin/arcxp-media seed --from-mysql --tunnel --batch pilot

# Include attachments without _arc_media_stub='1':
./bin/arcxp-media seed --from-mysql --tunnel --include-non-stubs --site 2

# Pre-stub staging test from wp_arcxp_migration_map_post:
./bin/arcxp-media seed --from-mysql --tunnel --source-mode map --site 2 --limit 1000
```

### Step 2: Download Binaries in Parallel

```bash
./bin/arcxp-media download --concurrency 64 --rps 150
# Multisite scoped:
./bin/arcxp-media download --batch pilot --concurrency 64 --rps 150
```
- Safe to press `Ctrl-C` anytime: in-flight results flush cleanly and remaining `in_progress` rows are requeued to `pending`.
- Retry transient failures after the main pass finishes:
  ```bash
  ./bin/arcxp-media download --retry-failed --max-attempts 5 --concurrency 32
  ```

### Step 3: Validate & Pack VIP Zip Chunks

Always run `--dry-run` first to review chunk counts and skipped extensions:
```bash
./bin/arcxp-media pack --batch pilot --size-mb 15360 --dry-run
```
Then pack and export any VIP-rejected files to CSV:
```bash
./bin/arcxp-media pack --batch pilot --size-mb 15360 --jobs 4 --report-skipped logs/skipped-pilot.csv
```

Default strict VIP compliance rules (filenames are **never** normalized):
- Full path length `len("/wp-content/uploads/" + dest_rel) <= 255` (`SKIPPED:path-too-long`)
- File exists on disk (`SKIPPED:missing-on-disk`), size > 0 (`SKIPPED:empty-file`), size `<= --max-file-mb` default 2048 MB (`SKIPPED:too-large`)
- No hidden path segments starting with `.` (`SKIPPED:hidden`)
- Extension present (`SKIPPED:no-extension`) and in allowlist `jpg,jpeg,jpe,png,gif,webp,ico,avif` (`SKIPPED:disallowed-ext:<ext>`)
- Override allowlist when explicitly approved: `--extra-ext jfif,pdf` or `--allow-ext ...` or `--allow-any-ext`.

### Step 4: Sequentially Import into WordPress VIP

Preview commands first:
```bash
./bin/arcxp-media import --app my-app.production --batch pilot --dry-run
```
Run sequential import (deletes each local `.zip` after confirmed exit 0 to reclaim disk):
```bash
./bin/arcxp-media import \
  --app my-app.production \
  --batch pilot \
  --max-retries 3 \
  --retry-delay 60 \
  --import-delay 10 \
  --delete-after-import
```
If hosting zips over HTTPS instead of passing local paths, add `--url-base https://vip-migration.rt.gw/zips`.

### Step 5: Export Backfill Manifest for WordPress Stub Cleanup

```bash
./bin/arcxp-media export-backfill --batch pilot --out logs/backfill-pilot.ndjson.gz
```
Feed this NDJSON.gz into your WP-CLI backfill command to remove `_arc_media_stub` and record `_wp_attachment_metadata['filesize']`.

---

## 5. Delta Runs (Incremental Catch-Up)

Repeat safely at any cadence (daily, pre-freeze, cutover):

```bash
# 1. Seed new/updated stubs (auto-creates a backup in backups/ first)
./bin/arcxp-media seed --manifest delta-2026-12-10.ndjson.gz --batch pilot

# 2. Download ONLY newly pending assets (NEVER pass --force)
./bin/arcxp-media download --batch pilot --concurrency 64

# 3. Pack ONLY newly completed, unpacked placements (chunk sequence resumes monotonically)
./bin/arcxp-media pack --batch pilot --size-mb 15360 --report-skipped logs/skipped-delta.csv

# 4. Import ONLY newly packed chunks
./bin/arcxp-media import --app my-app.production --batch pilot --delete-after-import

# 5. Export ONLY chunks imported since the previous backfill
./bin/arcxp-media export-backfill --batch pilot --since 2026-12-10T00:00:00Z --out logs/backfill-delta.ndjson.gz
```

---

## 6. SQLite Schema Reference (`media.db`)

- **`assets`** (1 row per unique canonical binary in `pool/`):
  `remote_id (PK), source_type, url, pool_rel, status (pending|in_progress|completed|failed|skipped), attempts, http_status, error, mime_type, file_size, etag, rmt_created, rmt_modified, downloaded_at, created_at, updated_at`
- **`placements`** (1 row per `(blog_id, remote_id)` attachment placement):
  `id (PK), remote_id (FK), blog_id, site_slug, wp_post_id, dest_rel, zip_chunk (NULL | <chunk_name> | SKIPPED:<reason>), created_at, updated_at`
- **`chunks`** (1 row per sealed `.zip` archive):
  `chunk_name (PK), blog_id, site_slug, chunk_seq, file_path, file_count, total_bytes, zip_bytes, status (packed|importing|imported|failed|deleted), attempts, error, vip_log_path, packed_at, imported_at, updated_at`

---

## 7. Troubleshooting

### Inspect progress & errors
```bash
./bin/arcxp-media status
./bin/arcxp-media status --json

# Group download failures by HTTP status
./bin/arcxp-media query "SELECT http_status, COUNT(*) FROM assets WHERE status='failed' GROUP BY http_status ORDER BY COUNT(*) DESC"

# Inspect skipped reasons
./bin/arcxp-media query "SELECT zip_chunk, COUNT(*) FROM placements WHERE zip_chunk LIKE 'SKIPPED:%' GROUP BY zip_chunk ORDER BY COUNT(*) DESC"

# Locate a specific image across sites and chunks
./bin/arcxp-media query "SELECT p.blog_id, p.site_slug, p.dest_rel, a.status, p.zip_chunk FROM placements p JOIN assets a ON a.remote_id=p.remote_id WHERE p.dest_rel LIKE '%<filename>%'"
```

### `pack` ran before `download` finished (`SKIPPED:missing-on-disk`)
```bash
# 1. Confirm download has finished and files exist in pool/
./bin/arcxp-media query "SELECT COUNT(*) FROM placements WHERE zip_chunk='SKIPPED:missing-on-disk'"

# 2. Re-queue ONLY missing-on-disk rows (do not clear legitimate VIP rejections)
./bin/arcxp-media query "UPDATE placements SET zip_chunk=NULL WHERE zip_chunk='SKIPPED:missing-on-disk'"

# 3. Re-run pack
./bin/arcxp-media pack
```

### Allow a previously skipped extension (e.g. `.jfif` approved by VIP)
```bash
./bin/arcxp-media query "UPDATE placements SET zip_chunk=NULL WHERE zip_chunk='SKIPPED:disallowed-ext:.jfif'"
./bin/arcxp-media pack --extra-ext jfif
```

### Retry a failed VIP import chunk
```bash
# Check error & log path
./bin/arcxp-media query "SELECT chunk_name, status, attempts, error, vip_log_path FROM chunks WHERE status='failed'"

# Re-run failed chunks (or one specific chunk)
./bin/arcxp-media import --app my-app.production --retry-failed
./bin/arcxp-media import --app my-app.production --chunk site02_pilot_chunk_0007.zip
```

### Restore a pre-seed backup
Every `seed` run saves a point-in-time snapshot in `backups/media-pre-seed-<timestamp>.db`. To restore:
```bash
cp backups/media-pre-seed-YYYYMMDD-HHMMSS.db media.db
rm -f media.db-wal media.db-shm
```
