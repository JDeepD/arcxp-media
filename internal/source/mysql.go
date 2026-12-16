package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// SSHConfig describes an optional SSH bastion through which MySQL is dialed.
type SSHConfig struct {
	Host                  string
	User                  string
	KeyPath               string
	KeyPassphrase         string
	Password              string
	KnownHostsPath        string // defaults to ~/.ssh/known_hosts
	InsecureIgnoreHostKey bool   // explicit opt-in escape hatch; false by default
}

// MySQLSource wraps a MySQL/MariaDB connection (optionally tunneled over SSH).
type MySQLSource struct {
	db        *sql.DB
	sshClient *ssh.Client
}

// OpenMySQL connects to MySQL/MariaDB. When sshCfg is non-nil, the TCP connection
// is tunneled through SSH without requiring manual `ssh -L` (and sshCfg.Host is required).
func OpenMySQL(dsn string, sshCfg *SSHConfig) (*MySQLSource, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("MySQL DSN is required (set ARCXP_MEDIA_MYSQL_DSN or --dsn)")
	}

	var client *ssh.Client
	if sshCfg != nil {
		if strings.TrimSpace(sshCfg.Host) == "" {
			return nil, fmt.Errorf("--tunnel requires --ssh-host (or ARCXP_MEDIA_SSH_HOST)")
		}
		c, err := dialSSH(sshCfg)
		if err != nil {
			return nil, fmt.Errorf("ssh dial %s: %w", sshCfg.Host, err)
		}
		client = c

		netName := fmt.Sprintf("arcxpssh-%d", time.Now().UnixNano())
		mysql.RegisterDialContext(netName, func(ctx context.Context, addr string) (net.Conn, error) {
			return c.Dial("tcp", addr)
		})
		if strings.Contains(dsn, "@tcp(") {
			dsn = strings.Replace(dsn, "@tcp(", "@"+netName+"(", 1)
		}
	}

	// Send literal values so MySQL plans keyset pagination with actual ID bounds.
	dsn = ensureDSNParam(dsn, "interpolateParams", "true")

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		if client != nil {
			_ = client.Close()
		}
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return &MySQLSource{db: db, sshClient: client}, nil
}

// DB exposes the underlying *sql.DB for ad-hoc query commands.
func (s *MySQLSource) DB() *sql.DB { return s.db }

// Close closes the DB pool and underlying SSH client (if any).
func (s *MySQLSource) Close() error {
	err := s.db.Close()
	if s.sshClient != nil {
		_ = s.sshClient.Close()
	}
	return err
}

func dialSSH(c *SSHConfig) (*ssh.Client, error) {
	var auths []ssh.AuthMethod
	if c.KeyPath != "" {
		key, err := os.ReadFile(c.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("read ssh key %q: %w", c.KeyPath, err)
		}
		var signer ssh.Signer
		if c.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(c.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(key)
		}
		if err != nil {
			return nil, fmt.Errorf("parse ssh key %q: %w", c.KeyPath, err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if c.Password != "" {
		auths = append(auths, ssh.Password(c.Password))
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("no SSH auth provided (set ARCXP_MEDIA_SSH_KEY or ARCXP_MEDIA_SSH_PASSWORD)")
	}

	hostKeyCallback, err := buildHostKeyCallback(c)
	if err != nil {
		return nil, err
	}

	host := strings.TrimSpace(c.Host)
	if !strings.Contains(host, ":") {
		host += ":22"
	}
	cfg := &ssh.ClientConfig{
		User:            c.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second,
	}
	return ssh.Dial("tcp", host, cfg)
}

func buildHostKeyCallback(c *SSHConfig) (ssh.HostKeyCallback, error) {
	if c.InsecureIgnoreHostKey {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	khPath := strings.TrimSpace(c.KnownHostsPath)
	if khPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, fmt.Errorf("cannot resolve ~/.ssh/known_hosts (set --ssh-known-hosts or ARCXP_MEDIA_SSH_KNOWN_HOSTS)")
		}
		khPath = filepath.Join(home, ".ssh", "known_hosts")
	}
	cb, err := knownhosts.New(khPath)
	if err != nil {
		return nil, fmt.Errorf("load SSH known_hosts %q: %w (add host with ssh-keyscan or pass --ssh-known-hosts; --ssh-insecure-host-key disables verification)", khPath, err)
	}
	return cb, nil
}

func ensureDSNParam(dsn, key, value string) string {
	if strings.Contains(dsn, key+"=") {
		return dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + key + "=" + value
}

// MySQLStubsOptions configures seeding directly from WordPress attachment tables
// (`wp_<blog_id>_posts` + `wp_<blog_id>_postmeta`).
type MySQLStubsOptions struct {
	TablePrefix     string // default "wp_"
	IDMetaKey       string // default "_arc_id"
	StubMetaKey     string // default "_arc_media_stub"
	OrigFileMetaKey string // default "_arc_original_file"
	IncludeNonStubs bool   // false = only rows carrying _arc_media_stub='1'
	ImageCDNBase    string
	Sites           []config.Site
	ModFrom         string
	ModTo           string
	Limit           int
	BatchSize       int
}

// MySQLSeedSummary reports seeding counts from MySQL.
type MySQLSeedSummary struct {
	RowsRead      int64
	RowsSkipped   int64
	AssetsNew     int64
	PlacementsNew int64
}

// StreamWordPressStubs reads attachment stubs from each site's WordPress tables
// using keyset pagination on `p.ID > ?` and calls emit per batch.
func (s *MySQLSource) StreamWordPressStubs(
	ctx context.Context,
	opts MySQLStubsOptions,
	emit func([]store.SeedItem) (store.SeedStats, error),
) (MySQLSeedSummary, error) {
	var sum MySQLSeedSummary
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	prefix := opts.TablePrefix
	if prefix == "" {
		prefix = "wp_"
	}
	if err := validateMySQLPrefix(prefix); err != nil {
		return sum, err
	}
	idMetaKey := opts.IDMetaKey
	if idMetaKey == "" {
		idMetaKey = "_arc_id"
	}
	stubMetaKey := opts.StubMetaKey
	if stubMetaKey == "" {
		stubMetaKey = "_arc_media_stub"
	}
	origFileMetaKey := opts.OrigFileMetaKey
	if origFileMetaKey == "" {
		origFileMetaKey = "_arc_original_file"
	}
	cdnBase := strings.TrimRight(opts.ImageCDNBase, "/")
	fromBound, hasFrom, err := ParseDateBound(opts.ModFrom, false)
	if err != nil {
		return sum, fmt.Errorf("invalid --from: %w", err)
	}
	toBound, hasTo, err := ParseDateBound(opts.ModTo, true)
	if err != nil {
		return sum, fmt.Errorf("invalid --to: %w", err)
	}
	var fromSQL, toSQL string
	if hasFrom {
		fromSQL = formatMySQLBound(fromBound)
	}
	if hasTo {
		toSQL = formatMySQLBound(toBound)
	}

	for _, site := range opts.Sites {
		postsTbl, metaTbl := blogTables(prefix, site.BlogID)
		exists, err := s.tableExists(ctx, postsTbl)
		if err != nil {
			return sum, fmt.Errorf("check table %s: %w", postsTbl, err)
		}
		if !exists {
			continue
		}
		qPostsTbl := quoteMySQLIdent(postsTbl)
		qMetaTbl := quoteMySQLIdent(metaTbl)

		var afterID int64
		for {
			if err := ctx.Err(); err != nil {
				return sum, err
			}

			batchLimit := opts.BatchSize
			if opts.Limit > 0 {
				rem := int64(opts.Limit) - sum.RowsRead
				if rem <= 0 {
					return sum, nil
				}
				if int64(batchLimit) > rem {
					batchLimit = int(rem)
				}
			}

			stubJoin := ""
			var args []any
			args = append(args, "_wp_attached_file", idMetaKey, origFileMetaKey)
			if !opts.IncludeNonStubs {
				stubJoin = fmt.Sprintf(`INNER JOIN %s ms ON ms.post_id = p.ID AND ms.meta_key = ? AND ms.meta_value = '1'`, qMetaTbl)
				args = append(args, stubMetaKey)
			}

			q := fmt.Sprintf(`
SELECT p.ID,
       COALESCE(ma.meta_value, '') AS arc_id,
       mf.meta_value               AS attached_file,
       COALESCE(mo.meta_value, '') AS orig_file,
       COALESCE(p.post_mime_type, ''),
       COALESCE(CAST(p.post_date_gmt AS CHAR), ''),
       COALESCE(CAST(p.post_modified_gmt AS CHAR), '')
FROM %s p
INNER JOIN %s mf ON mf.post_id = p.ID AND mf.meta_key = ?
LEFT JOIN  %s ma ON ma.post_id = p.ID AND ma.meta_key = ?
LEFT JOIN  %s mo ON mo.post_id = p.ID AND mo.meta_key = ?
%s
WHERE p.post_type = 'attachment'
  AND p.ID > ?`, qPostsTbl, qMetaTbl, qMetaTbl, qMetaTbl, stubJoin)

			args = append(args, afterID)
			if hasFrom {
				q += ` AND p.post_modified_gmt >= ?`
				args = append(args, fromSQL)
			}
			if hasTo {
				q += ` AND p.post_modified_gmt <= ?`
				args = append(args, toSQL)
			}
			q += ` ORDER BY p.ID ASC LIMIT ?`
			args = append(args, batchLimit)

			rows, err := s.db.QueryContext(ctx, q, args...)
			if err != nil {
				return sum, fmt.Errorf("query %s (blog %d): %w", postsTbl, site.BlogID, err)
			}

			items := make([]store.SeedItem, 0, batchLimit)
			count := 0
			for rows.Next() {
				count++
				var wpID int64
				var arcID, attached, origFile, mimeType, created, modified string
				if err := rows.Scan(&wpID, &arcID, &attached, &origFile, &mimeType, &created, &modified); err != nil {
					rows.Close()
					return sum, err
				}
				if wpID > afterID {
					afterID = wpID
				}

				remoteID := strings.TrimSpace(arcID)
				var poolRel, destRel string
				if remoteID != "" {
					// Arc-tracked attachment: deduplicate canonically across subsites.
					// When _arc_original_file is present (stub path pre-normalized to .jpg),
					// download from the original Arc path while keeping the normalized dest_rel.
					destPoolRel := config.PoolRelFromAttachedFile(attached)
					if destPoolRel == "" {
						sum.RowsSkipped++
						continue
					}
					poolRel = destPoolRel
					if orig := config.PoolRelFromAttachedFile(origFile); orig != "" {
						poolRel = orig
					}
					destRel = config.DestRelForBlog(site.BlogID, destPoolRel)
				} else {
					// WP-native attachment without _arc_id: keep site-scoped pool path and
					// remote_id so distinct subsites with identical sub-paths never collide.
					destRel = config.DestRelForBlog(site.BlogID, attached)
					if destRel == "" {
						sum.RowsSkipped++
						continue
					}
					poolRel = destRel
					remoteID = fmt.Sprintf("blog%d:%s", site.BlogID, destRel)
				}
				dlURL := cdnBase + "/" + strings.TrimLeft(poolRel, "/")

				items = append(items, store.SeedItem{
					RemoteID:   remoteID,
					SourceType: "photo",
					URL:        dlURL,
					PoolRel:    poolRel,
					MimeType:   strings.TrimSpace(mimeType),
					RmtCreated: NormalizeTimestampUTC(created),
					RmtMod:     NormalizeTimestampUTC(modified),
					BlogID:     site.BlogID,
					SiteSlug:   site.Slug,
					WPPostID:   wpID,
					DestRel:    destRel,
				})
				sum.RowsRead++
			}
			if err := rows.Close(); err != nil {
				return sum, err
			}
			if err := rows.Err(); err != nil {
				return sum, err
			}

			if len(items) > 0 {
				st, err := emit(items)
				if err != nil {
					return sum, err
				}
				sum.AssetsNew += int64(st.AssetsInserted)
				sum.PlacementsNew += int64(st.PlacementsNew)
			}

			if count < batchLimit {
				break
			}
		}
	}

	return sum, nil
}

// MySQLMapOptions configures seeding from the `wp_arcxp_migration_map_post` table
// (useful on staging before WordPress attachment stubs are generated).
type MySQLMapOptions struct {
	MapTable     string // default "wp_arcxp_migration_map_post"
	PostType     string // default "photo"
	ImageCDNBase string
	TargetSite   config.Site // single target blog to attach placements to (optional: BlogID 0 = assets only)
	ModFrom      string
	ModTo        string
	Limit        int
	BatchSize    int
}

type arcPhotoPayload struct {
	URL        string `json:"url"`
	MimeType   string `json:"mime_type"`
	Type       string `json:"type"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Additional struct {
		MimeType string `json:"mime_type"`
	} `json:"additional_properties"`
}

// StreamMigrationMap reads photo records from `wp_arcxp_migration_map_post` via keyset pagination.
func (s *MySQLSource) StreamMigrationMap(
	ctx context.Context,
	opts MySQLMapOptions,
	emit func([]store.SeedItem) (store.SeedStats, error),
) (MySQLSeedSummary, error) {
	var sum MySQLSeedSummary
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	table := opts.MapTable
	if table == "" {
		table = "wp_arcxp_migration_map_post"
	}
	qTable, err := validateAndQuoteMySQLTable(table)
	if err != nil {
		return sum, err
	}
	postType := opts.PostType
	if postType == "" {
		postType = "photo"
	}
	fromBound, hasFrom, err := ParseDateBound(opts.ModFrom, false)
	if err != nil {
		return sum, fmt.Errorf("invalid --from: %w", err)
	}
	toBound, hasTo, err := ParseDateBound(opts.ModTo, true)
	if err != nil {
		return sum, fmt.Errorf("invalid --to: %w", err)
	}
	var fromSQL, toSQL string
	if hasFrom {
		fromSQL = formatMySQLBound(fromBound)
	}
	if hasTo {
		toSQL = formatMySQLBound(toBound)
	}

	var afterID int64
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}

		batchLimit := opts.BatchSize
		if opts.Limit > 0 {
			rem := int64(opts.Limit) - sum.RowsRead
			if rem <= 0 {
				return sum, nil
			}
			if int64(batchLimit) > rem {
				batchLimit = int(rem)
			}
		}

		q := fmt.Sprintf(`
SELECT id, remote_id, COALESCE(wp_id, 0), COALESCE(remote_data, ''),
       COALESCE(CAST(rmt_created AS CHAR), ''), COALESCE(CAST(rmt_modified AS CHAR), '')
FROM %s
WHERE posttype = ? AND id > ?`, qTable)
		args := []any{postType, afterID}
		if hasFrom {
			q += ` AND rmt_modified >= ?`
			args = append(args, fromSQL)
		}
		if hasTo {
			q += ` AND rmt_modified <= ?`
			args = append(args, toSQL)
		}
		q += ` ORDER BY id ASC LIMIT ?`
		args = append(args, batchLimit)

		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return sum, fmt.Errorf("query %s: %w", table, err)
		}

		items := make([]store.SeedItem, 0, batchLimit)
		count := 0
		for rows.Next() {
			count++
			var id, wpID int64
			var remoteID, remoteData, created, modified string
			if err := rows.Scan(&id, &remoteID, &wpID, &remoteData, &created, &modified); err != nil {
				rows.Close()
				return sum, err
			}
			if id > afterID {
				afterID = id
			}

			var payload arcPhotoPayload
			if remoteData != "" {
				_ = json.Unmarshal([]byte(remoteData), &payload)
			}
			if payload.URL == "" {
				sum.RowsSkipped++
				continue
			}
			poolRel := poolRelFromURL(payload.URL)
			if poolRel == "" {
				sum.RowsSkipped++
				continue
			}
			mimeType := payload.Additional.MimeType
			if mimeType == "" {
				mimeType = payload.MimeType
			}

			item := store.SeedItem{
				RemoteID:   remoteID,
				SourceType: "photo",
				URL:        payload.URL,
				PoolRel:    poolRel,
				MimeType:   mimeType,
				Width:      payload.Width,
				Height:     payload.Height,
				RmtCreated: NormalizeTimestampUTC(created),
				RmtMod:     NormalizeTimestampUTC(modified),
				WPPostID:   wpID,
			}
			if opts.TargetSite.BlogID > 0 {
				item.BlogID = opts.TargetSite.BlogID
				item.SiteSlug = opts.TargetSite.Slug
				item.DestRel = config.DestRelForBlog(opts.TargetSite.BlogID, poolRel)
			}
			items = append(items, item)
			sum.RowsRead++
		}
		if err := rows.Close(); err != nil {
			return sum, err
		}
		if err := rows.Err(); err != nil {
			return sum, err
		}

		if len(items) > 0 {
			st, err := emit(items)
			if err != nil {
				return sum, err
			}
			sum.AssetsNew += int64(st.AssetsInserted)
			sum.PlacementsNew += int64(st.PlacementsNew)
		}
		if count < batchLimit {
			break
		}
	}

	return sum, nil
}

func blogTables(prefix string, blogID int) (posts, postmeta string) {
	if blogID <= 1 {
		return prefix + "posts", prefix + "postmeta"
	}
	return fmt.Sprintf("%s%d_posts", prefix, blogID), fmt.Sprintf("%s%d_postmeta", prefix, blogID)
}

func isValidMySQLIdentPart(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func validateMySQLPrefix(prefix string) error {
	if !isValidMySQLIdentPart(prefix) {
		return fmt.Errorf("invalid MySQL table prefix %q (only ASCII letters, digits, and underscores allowed)", prefix)
	}
	return nil
}

func validateAndQuoteMySQLTable(table string) (string, error) {
	parts := strings.Split(table, ".")
	if len(parts) < 1 || len(parts) > 2 {
		return "", fmt.Errorf("invalid MySQL table name %q", table)
	}
	quoted := make([]string, len(parts))
	for i, part := range parts {
		if !isValidMySQLIdentPart(part) {
			return "", fmt.Errorf("invalid MySQL table identifier %q (only ASCII letters, digits, underscores, and optional db.table allowed)", table)
		}
		quoted[i] = "`" + part + "`"
	}
	return strings.Join(quoted, "."), nil
}

func quoteMySQLIdent(ident string) string {
	return "`" + ident + "`"
}

func (s *MySQLSource) tableExists(ctx context.Context, tableName string) (bool, error) {
	var found string
	err := s.db.QueryRowContext(ctx, `SHOW TABLES LIKE ?`, tableName).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found != "", nil
}
