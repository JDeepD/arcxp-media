package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

// Version is set at build time via -ldflags.
var Version = "dev"

// cfg is initialized at package-var init time (before any subcommand init() runs)
// so flag defaults across all cmd/*.go files see .env and ARCXP_MEDIA_* env vars
// regardless of filename alphabetical order.
var cfg = func() config.Config {
	_ = godotenv.Load()
	return config.FromEnv()
}()

var rootCmd = &cobra.Command{
	Use:   "arcxp-media",
	Short: "Arc XP WordPress media migration CLI for WordPress VIP",
	Long: `arcxp-media tracks, downloads, packs, and uploads Arc XP WordPress media
into WordPress VIP from a single SQLite source of truth (media.db).

Pipeline:
  seed  ->  download  ->  verify  ->  normalize  ->  pack -> import (or upload)  ->  export-backfill`,
	SilenceUsage: true,
	Version:      Version,
}

func init() {
	pf := rootCmd.PersistentFlags()
	pf.StringVar(&cfg.DBPath, "db", cfg.DBPath, "Path to SQLite tracking database (ARCXP_MEDIA_DB)")
	pf.StringVar(&cfg.PoolDir, "pool", cfg.PoolDir, "Directory for canonical downloaded binaries (ARCXP_MEDIA_POOL_DIR)")
	pf.StringVar(&cfg.ZipsDir, "zips", cfg.ZipsDir, "Directory for packed VIP zip archives (ARCXP_MEDIA_ZIPS_DIR)")
	pf.StringVar(&cfg.LogsDir, "logs", cfg.LogsDir, "Directory for run and VIP import logs (ARCXP_MEDIA_LOGS_DIR)")
	pf.StringVar(&cfg.BackupsDir, "backups", cfg.BackupsDir, "Directory for automatic pre-seed DB snapshots (ARCXP_MEDIA_BACKUPS_DIR)")
	pf.StringVar(&cfg.SitesFile, "sites-file", cfg.SitesFile, "Optional JSON file overriding multisite blog/batch definitions (ARCXP_MEDIA_SITES_FILE)")
}

// Execute runs the root command with SIGINT/SIGTERM handling.
func Execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	rootCmd.SetContext(ctx)
	return rootCmd.Execute()
}

func loadRegistry() (*config.SiteRegistry, error) {
	return config.LoadSiteRegistry(cfg.SitesFile)
}

func openStore() (*store.Store, error) {
	return store.Open(cfg.DBPath)
}

func formatBytes(b int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
		TB = 1024 * GB
	)
	switch {
	case b >= TB:
		return fmt.Sprintf("%.2f TB", float64(b)/float64(TB))
	case b >= GB:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.2f MB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func expandUserPath(p string) string {
	if len(p) >= 2 && p[:2] == "~/" {
		if home, err := os.UserHomeDir(); err == nil {
			return home + p[1:]
		}
	}
	return p
}
