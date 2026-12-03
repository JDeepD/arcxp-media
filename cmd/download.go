package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/downloader"
)

func init() {
	var (
		siteArg     string
		batchArg    string
		sourceType  string
		concurrency int
		rps         float64
		maxMbps     float64
		maxAttempts int
		timeoutSec  int
		retryFailed bool
		force       bool
		limit       int
	)

	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download pending canonical assets into pool/ using a native HTTP/2 worker pool",
		Long: `Downloads pending assets referenced by the target site/batch once into pool/.
Shared assets across multiple subsites are only fetched once.

Supports graceful Ctrl-C shutdown, os.Stat skip-existing fast-path, RPS and
Mbps throttling, and shared adaptive Retry-After backoff on 429/503 responses.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			sites, err := reg.ResolveTargets(siteArg, batchArg)
			if err != nil {
				return err
			}

			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			if force {
				fmt.Fprintln(cmd.ErrOrStderr(), "WARNING: --force enabled — re-downloading already completed assets")
			}

			dl := downloader.New(st, downloader.Options{
				PoolDir:     cfg.PoolDir,
				BlogIDs:     config.BlogIDs(sites),
				SourceType:  sourceType,
				Concurrency: concurrency,
				RPS:         rps,
				MaxMbps:     maxMbps,
				MaxAttempts: maxAttempts,
				Timeout:     time.Duration(timeoutSec) * time.Second,
				RetryFailed: retryFailed,
				Force:       force,
				Limit:       limit,
				ProgressFn: func(s downloader.Stats) {
					secs := s.Elapsed.Seconds()
					if secs < 0.001 {
						secs = 0.001
					}
					rateFiles := float64(s.Completed) / secs
					rateMB := (float64(s.BytesWritten) / (1024 * 1024)) / secs
					fmt.Fprintf(cmd.ErrOrStderr(),
						"[download] completed=%d (existing=%d) failed=%d 429/503=%d downloaded=%s rate=%.1f/s (%.2f MB/s) elapsed=%s\n",
						s.Completed, s.Existing, s.Failed, s.RateLimited,
						formatBytes(s.BytesWritten), rateFiles, rateMB, s.Elapsed.Round(time.Second))
				},
			})

			stats, err := dl.Run(cmd.Context())
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			if errors.Is(err, context.Canceled) {
				fmt.Fprintln(cmd.ErrOrStderr(), "interrupted: in-flight results flushed and remaining jobs requeued cleanly")
			}
			fmt.Printf("download summary: completed=%d existing=%d failed=%d bytes=%s elapsed=%s\n",
				stats.Completed, stats.Existing, stats.Failed,
				formatBytes(stats.BytesWritten), stats.Elapsed.Round(time.Millisecond))
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&sourceType, "source-type", "", "Filter by asset source_type (e.g. photo, avatar, resizer)")
	f.IntVar(&concurrency, "concurrency", cfg.Concurrency, "Concurrent HTTP/2 download workers (ARCXP_MEDIA_CONCURRENCY)")
	f.Float64Var(&rps, "rps", cfg.RPS, "Max HTTP requests per second, 0 = unlimited (ARCXP_MEDIA_RPS)")
	f.Float64Var(&maxMbps, "max-mbps", cfg.MaxMbps, "Max download bandwidth in Mbps, 0 = unlimited (ARCXP_MEDIA_MAX_MBPS)")
	f.IntVar(&maxAttempts, "max-attempts", cfg.MaxAttempts, "Max attempts when --retry-failed is set (ARCXP_MEDIA_MAX_ATTEMPTS)")
	f.IntVar(&timeoutSec, "timeout", cfg.TimeoutSec, "HTTP response-header and idle body-read timeout in seconds (ARCXP_MEDIA_TIMEOUT_SEC)")
	f.BoolVar(&retryFailed, "retry-failed", false, "Also retry failed assets with attempts < --max-attempts")
	f.BoolVar(&force, "force", false, "Re-download even completed/existing files (never use on routine deltas)")
	f.IntVar(&limit, "limit", 0, "Maximum assets to download in this run (0 = unlimited)")

	rootCmd.AddCommand(cmd)
}
