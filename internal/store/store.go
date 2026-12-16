package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion identifies the SQLite schema revision persisted in the meta table.
const SchemaVersion = "4"

// Asset download lifecycle statuses.
const (
	AssetPending    = "pending"
	AssetInProgress = "in_progress"
	AssetCompleted  = "completed"
	AssetFailed     = "failed"
)

// Chunk lifecycle statuses.
const (
	ChunkPacked    = "packed"
	ChunkImporting = "importing"
	ChunkImported  = "imported"
	ChunkFailed    = "failed"
	ChunkDeleted   = "deleted"
)

// Store wraps the single-writer SQLite tracking database (`media.db`).
// It holds canonical assets (downloaded once into pool/), per-site multisite
// placements, packed zip chunks, and VIP import state.
type Store struct {
	db   *sql.DB
	path string
}

// Open creates/opens the SQLite database at path with WAL mode and applies the schema.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %q: %w", dir, err)
		}
	}

	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// SQLite supports a single writer at a time; keep pool at 1 to avoid SQLITE_BUSY churn.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", path, err)
	}

	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) DB() *sql.DB  { return s.db }
func (s *Store) Path() string { return s.path }

// Backup creates a consistent point-in-time SQLite snapshot using VACUUM INTO.
// Returns the created backup path (or empty string if DB has no assets yet).
func (s *Store) Backup(backupDir, label string) (string, error) {
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM assets`).Scan(&count); err != nil {
		return "", fmt.Errorf("count assets before backup: %w", err)
	}
	if count == 0 {
		return "", nil
	}

	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return "", fmt.Errorf("create backup dir %q: %w", backupDir, err)
	}
	if label == "" {
		label = "snapshot"
	}
	ts := time.Now().UTC().Format("20060102-150405")
	dest := filepath.Join(backupDir, fmt.Sprintf("media-%s-%s.db", label, ts))
	if _, err := os.Stat(dest); err == nil {
		for i := 1; i < 1000; i++ {
			cand := filepath.Join(backupDir, fmt.Sprintf("media-%s-%s-%d.db", label, ts, i))
			if _, err := os.Stat(cand); os.IsNotExist(err) {
				dest = cand
				break
			}
		}
	}

	if _, err := s.db.Exec(`VACUUM INTO ?`, dest); err != nil {
		return "", fmt.Errorf("sqlite backup to %q: %w", dest, err)
	}
	return dest, nil
}

// PruneBackups deletes old media-*.db snapshots in backupDir, keeping the `keep` newest.
// When keep <= 0, pruning is disabled and 0 is returned. Unrelated files are never touched.
func PruneBackups(backupDir string, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read backup dir %q: %w", backupDir, err)
	}

	type bkFile struct {
		path    string
		name    string
		modTime time.Time
	}
	var files []bkFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "media-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, bkFile{
			path:    filepath.Join(backupDir, name),
			name:    name,
			modTime: info.ModTime(),
		})
	}
	if len(files) <= keep {
		return 0, nil
	}

	// Sort newest first (ModTime descending, tie-break by name descending).
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].name > files[j].name
	})

	removed := 0
	for _, f := range files[keep:] {
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("remove old backup %q: %w", f.path, err)
		}
		removed++
	}
	return removed, nil
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS assets (
    remote_id     TEXT    PRIMARY KEY,
    source_type   TEXT    NOT NULL DEFAULT 'photo',
    url           TEXT    NOT NULL,
    pool_rel      TEXT    NOT NULL,
    status        TEXT    NOT NULL DEFAULT 'pending',
    attempts      INTEGER NOT NULL DEFAULT 0,
    http_status   INTEGER,
    error         TEXT,
    mime_type     TEXT,
    file_size     INTEGER,
    width         INTEGER,
    height        INTEGER,
    etag          TEXT,
    rmt_created   TEXT,
    rmt_modified  TEXT,
    downloaded_at TEXT,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_assets_status            ON assets(status);
CREATE INDEX IF NOT EXISTS idx_assets_status_order      ON assets(status, created_at, remote_id);
CREATE INDEX IF NOT EXISTS idx_assets_type_status_order ON assets(source_type, status, created_at, remote_id);
CREATE INDEX IF NOT EXISTS idx_assets_order             ON assets(created_at, remote_id);
CREATE INDEX IF NOT EXISTS idx_assets_modified          ON assets(rmt_modified);
CREATE INDEX IF NOT EXISTS idx_assets_pool_rel          ON assets(pool_rel);

CREATE TABLE IF NOT EXISTS placements (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    remote_id     TEXT    NOT NULL REFERENCES assets(remote_id),
    blog_id       INTEGER NOT NULL,
    site_slug     TEXT    NOT NULL,
    wp_post_id    INTEGER,
    dest_rel      TEXT    NOT NULL,
    zip_chunk     TEXT,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL,
    UNIQUE(blog_id, remote_id)
);

CREATE INDEX IF NOT EXISTS idx_placements_blog_chunk ON placements(blog_id, zip_chunk);
CREATE INDEX IF NOT EXISTS idx_placements_site_chunk ON placements(site_slug, zip_chunk);
CREATE INDEX IF NOT EXISTS idx_placements_remote_id  ON placements(remote_id);
CREATE INDEX IF NOT EXISTS idx_placements_dest_rel   ON placements(dest_rel);
CREATE INDEX IF NOT EXISTS idx_placements_unpacked   ON placements(blog_id, id) WHERE zip_chunk IS NULL;
CREATE INDEX IF NOT EXISTS idx_placements_skipped    ON placements(zip_chunk) WHERE zip_chunk LIKE 'SKIPPED:%';

CREATE TABLE IF NOT EXISTS chunks (
    chunk_name    TEXT    PRIMARY KEY,
    blog_id       INTEGER NOT NULL,
    site_slug     TEXT    NOT NULL,
    chunk_seq     INTEGER NOT NULL,
    file_path     TEXT    NOT NULL,
    file_count    INTEGER NOT NULL,
    total_bytes   INTEGER NOT NULL,
    zip_bytes     INTEGER NOT NULL,
    status        TEXT    NOT NULL DEFAULT 'packed',
    attempts      INTEGER NOT NULL DEFAULT 0,
    error         TEXT,
    vip_log_path  TEXT,
    packed_at     TEXT    NOT NULL,
    imported_at   TEXT,
    updated_at    TEXT    NOT NULL,
    UNIQUE(blog_id, chunk_seq)
);

CREATE INDEX IF NOT EXISTS idx_chunks_blog_status ON chunks(blog_id, status);
CREATE INDEX IF NOT EXISTS idx_chunks_status      ON chunks(status);

CREATE TABLE IF NOT EXISTS asset_rewrites (
    remote_id     TEXT    PRIMARY KEY REFERENCES assets(remote_id),
    old_pool_rel  TEXT    NOT NULL,
    new_pool_rel  TEXT    NOT NULL,
    action        TEXT    NOT NULL,
    old_mime      TEXT,
    new_mime      TEXT    NOT NULL,
    old_size      INTEGER,
    new_size      INTEGER NOT NULL,
    old_etag      TEXT,
    width         INTEGER,
    height        INTEGER,
    normalized_at TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_asset_rewrites_action       ON asset_rewrites(action);
CREATE INDEX IF NOT EXISTS idx_asset_rewrites_old_pool_rel ON asset_rewrites(old_pool_rel);

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`

	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("apply sqlite schema: %w", err)
	}
	if err := s.ensureColumns("assets", []struct {
		name string
		ddl  string
	}{
		{"width", "INTEGER"},
		{"height", "INTEGER"},
	}); err != nil {
		return err
	}
	if err := s.SetMeta("schema_version", SchemaVersion); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	return nil
}

func (s *Store) ensureColumns(table string, cols []struct {
	name string
	ddl  string
}) error {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspect %s columns: %w", table, err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan %s table_info: %w", table, err)
		}
		existing[strings.ToLower(name)] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range cols {
		if existing[strings.ToLower(c.name)] {
			continue
		}
		if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, c.name, c.ddl)); err != nil {
			return fmt.Errorf("add column %s.%s: %w", table, c.name, err)
		}
	}
	return nil
}

// GetMeta returns the stored value for key in the meta table (or "" if absent).
func (s *Store) GetMeta(key string) (string, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read meta %q: %w", key, err)
	}
	return val, nil
}

// SetMeta upserts a key/value pair in the meta table.
func (s *Store) SetMeta(key, value string) error {
	if _, err := s.db.Exec(`
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value
`, key, value); err != nil {
		return fmt.Errorf("write meta %q: %w", key, err)
	}
	return nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func intArgs(ids []int) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
