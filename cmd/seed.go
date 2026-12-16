package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/lockfile"
	"github.com/jdeepd/arcxp-media/internal/source"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func init() {
	var (
		manifestPath    string
		fromMySQL       bool
		sourceMode      string
		includeNonStubs bool
		mysqlDSN        string
		useTunnel       bool
		sshHost         string
		sshUser         string
		sshKey             string
		sshPassphrase      string
		sshPassword        string
		sshKnownHosts      string
		sshInsecureHostKey bool
		tablePrefix     string
		mapTable        string
		idMetaKey       string
		stubMetaKey     string
		origFileMetaKey string
		cdnBase         string
		siteArg         string
		batchArg        string
		modFrom         string
		modTo           string
		limit           int
		batchSize       int
		noBackup        bool
		keepBackups     int
	)

	cmd := &cobra.Command{
		Use:   "seed",
		Short: "Idempotently seed assets and per-site placements from WordPress",
		Long: `Seed media.db from either a WordPress stub manifest (--manifest <file.ndjson[.gz]|->)
or directly from WordPress MySQL/MariaDB (--from-mysql [--tunnel]).

Existing asset download status and placement zip_chunk values are NEVER reset.
Unless --no-backup is passed, an automatic SQLite snapshot is saved in backups/ before seeding.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if manifestPath == "" && !fromMySQL {
				return fmt.Errorf("specify either --manifest <file.ndjson[.gz]|-> or --from-mysql")
			}
			if manifestPath != "" && fromMySQL {
				return fmt.Errorf("cannot specify both --manifest and --from-mysql")
			}

			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			targetSites, err := reg.ResolveTargets(siteArg, batchArg)
			if err != nil {
				return err
			}

			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			lock, err := lockfile.AcquireForDB(st.Path(), "seed")
			if err != nil {
				return err
			}
			defer lock.Release()

			if !noBackup {
				if bkPath, err := st.Backup(cfg.BackupsDir, "pre-seed"); err != nil {
					return err
				} else if bkPath != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "backup saved: %s\n", bkPath)
					if pruned, err := store.PruneBackups(cfg.BackupsDir, keepBackups); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: prune old backups: %v\n", err)
					} else if pruned > 0 {
						fmt.Fprintf(cmd.ErrOrStderr(), "pruned %d old backup(s) (keeping latest %d)\n", pruned, keepBackups)
					}
				}
			}

			started := time.Now()

			if manifestPath != "" {
				var allowed map[int]bool
				if len(targetSites) > 0 {
					allowed = make(map[int]bool, len(targetSites))
					for _, s := range targetSites {
						allowed[s.BlogID] = true
					}
				}
				sum, err := source.StreamManifest(source.ManifestOptions{
					Path:         manifestPath,
					ImageCDNBase: cdnBase,
					Registry:     reg,
					AllowedBlogs: allowed,
					ModFrom:      modFrom,
					ModTo:        modTo,
					Limit:        limit,
					BatchSize:    batchSize,
				}, func(items []store.SeedItem) (store.SeedStats, error) {
					return st.UpsertSeedBatch(items)
				})
				if err != nil {
					return err
				}
				fmt.Printf("seed (manifest) done in %s: lines=%d matched=%d skipped=%d assets_new=%d placements_new=%d\n",
					time.Since(started).Round(time.Millisecond),
					sum.LinesRead, sum.RowsMatched, sum.RowsSkipped, sum.AssetsNew, sum.PlacementsNew)
				return nil
			}

			// MySQL source.
			var sshCfg *source.SSHConfig
			if useTunnel {
				sshCfg = &source.SSHConfig{
					Host:                  sshHost,
					User:                  sshUser,
					KeyPath:               expandUserPath(sshKey),
					KeyPassphrase:         sshPassphrase,
					Password:              sshPassword,
					KnownHostsPath:        expandUserPath(sshKnownHosts),
					InsecureIgnoreHostKey: sshInsecureHostKey,
				}
			}
			ms, err := source.OpenMySQL(mysqlDSN, sshCfg)
			if err != nil {
				return err
			}
			defer ms.Close()

			sitesToQuery := targetSites
			if len(sitesToQuery) == 0 {
				sitesToQuery = reg.All()
			}

			mode := strings.ToLower(strings.TrimSpace(sourceMode))
			switch mode {
			case "stubs":
				sum, err := ms.StreamWordPressStubs(cmd.Context(), source.MySQLStubsOptions{
					TablePrefix:     tablePrefix,
					IDMetaKey:       idMetaKey,
					StubMetaKey:     stubMetaKey,
					OrigFileMetaKey: origFileMetaKey,
					IncludeNonStubs: includeNonStubs,
					ImageCDNBase:    cdnBase,
					Sites:           sitesToQuery,
					ModFrom:         modFrom,
					ModTo:           modTo,
					Limit:           limit,
					BatchSize:       batchSize,
				}, func(items []store.SeedItem) (store.SeedStats, error) {
					return st.UpsertSeedBatch(items)
				})
				if err != nil {
					return err
				}
				fmt.Printf("seed (mysql stubs) done in %s: rows=%d skipped=%d assets_new=%d placements_new=%d\n",
					time.Since(started).Round(time.Millisecond),
					sum.RowsRead, sum.RowsSkipped, sum.AssetsNew, sum.PlacementsNew)
				return nil

			case "map":
				var target config.Site
				if len(targetSites) == 1 {
					target = targetSites[0]
				} else if len(targetSites) > 1 {
					return fmt.Errorf("--source-mode map accepts at most one --site (or omit --site to seed org-wide assets only)")
				}
				sum, err := ms.StreamMigrationMap(cmd.Context(), source.MySQLMapOptions{
					MapTable:     mapTable,
					PostType:     "photo",
					ImageCDNBase: cdnBase,
					TargetSite:   target,
					ModFrom:      modFrom,
					ModTo:        modTo,
					Limit:        limit,
					BatchSize:    batchSize,
				}, func(items []store.SeedItem) (store.SeedStats, error) {
					return st.UpsertSeedBatch(items)
				})
				if err != nil {
					return err
				}
				fmt.Printf("seed (mysql map) done in %s: rows=%d skipped=%d assets_new=%d placements_new=%d\n",
					time.Since(started).Round(time.Millisecond),
					sum.RowsRead, sum.RowsSkipped, sum.AssetsNew, sum.PlacementsNew)
				return nil

			default:
				return fmt.Errorf("invalid --source-mode %q (valid: stubs, map)", sourceMode)
			}
		},
	}

	f := cmd.Flags()
	f.StringVar(&manifestPath, "manifest", "", "Path to WordPress stub manifest (.ndjson, .ndjson.gz, or - for stdin)")
	f.BoolVar(&fromMySQL, "from-mysql", false, "Seed directly from WordPress MariaDB/MySQL")
	f.StringVar(&sourceMode, "source-mode", "stubs", "MySQL seeding mode: stubs (wp_<id>_posts attachments) or map (arcxp_migration_map_post)")
	f.BoolVar(&includeNonStubs, "include-non-stubs", false, "In stubs mode, include attachments without _arc_media_stub=1")
	f.StringVar(&mysqlDSN, "dsn", cfg.MySQLDSN, "MySQL DSN; prefer ARCXP_MEDIA_MYSQL_DSN/.env to avoid exposing secrets in ps")
	f.BoolVar(&useTunnel, "tunnel", false, "Dial MySQL through SSH bastion (ARCXP_MEDIA_SSH_*)")
	f.StringVar(&sshHost, "ssh-host", cfg.SSHHost, "SSH bastion host[:port] (ARCXP_MEDIA_SSH_HOST)")
	f.StringVar(&sshUser, "ssh-user", cfg.SSHUser, "SSH bastion user (ARCXP_MEDIA_SSH_USER)")
	f.StringVar(&sshKey, "ssh-key", cfg.SSHKeyPath, "SSH private key path (ARCXP_MEDIA_SSH_KEY)")
	f.StringVar(&sshPassphrase, "ssh-passphrase", cfg.SSHKeyPassphrase, "SSH key passphrase; prefer ARCXP_MEDIA_SSH_KEY_PASSPHRASE/.env")
	f.StringVar(&sshPassword, "ssh-password", cfg.SSHPassword, "SSH password; prefer ARCXP_MEDIA_SSH_PASSWORD/.env")
	f.StringVar(&sshKnownHosts, "ssh-known-hosts", cfg.SSHKnownHosts, "Path to SSH known_hosts file for host key verification (default ~/.ssh/known_hosts) (ARCXP_MEDIA_SSH_KNOWN_HOSTS)")
	f.BoolVar(&sshInsecureHostKey, "ssh-insecure-host-key", cfg.SSHInsecureHostKey, "Disable SSH host key verification (INSECURE; use only when known_hosts is unavailable)")
	f.StringVar(&tablePrefix, "table-prefix", cfg.MySQLTablePrefix, "WordPress table prefix (ARCXP_MEDIA_MYSQL_TABLE_PREFIX)")
	f.StringVar(&mapTable, "map-table", cfg.MySQLMapTable, "Migration map table name for --source-mode map (ARCXP_MEDIA_MYSQL_MAP_TABLE)")
	f.StringVar(&idMetaKey, "id-meta-key", cfg.MySQLIDMetaKey, "Postmeta key holding Arc ID (ARCXP_MEDIA_MYSQL_ID_META_KEY)")
	f.StringVar(&stubMetaKey, "stub-meta-key", cfg.MySQLStubMetaKey, "Postmeta key flagging stubs (ARCXP_MEDIA_MYSQL_STUB_META_KEY)")
	f.StringVar(&origFileMetaKey, "orig-file-meta-key", cfg.MySQLOrigFileMetaKey, "Postmeta key holding pre-normalized Arc path (ARCXP_MEDIA_MYSQL_ORIG_FILE_META_KEY)")
	f.StringVar(&cdnBase, "cdn-base", cfg.ImageCDNBase, "Arc image CDN base URL (ARCXP_MEDIA_IMAGE_CDN)")
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated (e.g. main or 2,3)")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&modFrom, "from", "", "Filter modified timestamp >= value (YYYY-MM-DD or RFC3339)")
	f.StringVar(&modTo, "to", "", "Filter modified timestamp <= value (YYYY-MM-DD or RFC3339)")
	f.IntVar(&limit, "limit", 0, "Maximum rows to seed (0 = unlimited)")
	f.IntVar(&batchSize, "batch-size", 2000, "Rows per SQLite upsert transaction")
	f.BoolVar(&noBackup, "no-backup", false, "Skip automatic pre-seed SQLite snapshot")
	f.IntVar(&keepBackups, "keep-backups", cfg.KeepBackups, "Number of pre-seed SQLite snapshots to retain (0 = unlimited) (ARCXP_MEDIA_KEEP_BACKUPS)")

	rootCmd.AddCommand(cmd)
}
