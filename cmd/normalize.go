package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/normalizer"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func init() {
	var (
		siteArg        string
		batchArg       string
		sourceType     string
		allowExt       string
		passthroughExt string
		quality        int
		concurrency    int
		maxDecodeMP    int
		limit          int
		dryRun         bool
		quarantineDir  string
		heicTool       string
		reportPath     string
		asJSON         bool
		noBackup       bool
		keepBackups    int
	)

	cmd := &cobra.Command{
		Use:   "normalize",
		Short: "Normalize non-VIP pool extensions (.jfif, .tif, .bmp, .heic, malformed) to .jpg",
		Long: `Inspects completed pool/ assets whose filename extension is not in the VIP
allowlist or passthrough list (e.g. .jfif, .tif, .tiff, .bmp, .heic, .jpglarge,
malformed or missing extensions) and deterministically normalizes them to .jpg:

  - JPEG bytes (.jfif, .jpglarge, etc.): lossless atomic rename to .jpg (S3 ETag preserved)
  - TIFF/BMP/PNG/GIF/WebP bytes:         pure-Go transcode to .jpg (white alpha flatten, TIFF EXIF orient)
  - HEIC/HEIF bytes:                     optional external tool (heif-convert, magick, convert, ffmpeg) -> .jpg
  - Videos (.mp4) & non-images:          skipped untouched

Normal .jpg/.jpeg/.png/.gif/.webp/.ico/.avif/.mp4 assets are NEVER touched.
Every applied change is recorded in the asset_rewrites table (exportable via
'arcxp-media export-rewrites'), updates unpacked/skipped placements, and runs
under both download and pack locks with an automatic pre-normalize DB backup.`,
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

			if !dryRun && !noBackup {
				fmt.Fprintln(cmd.ErrOrStderr(), "[normalize] creating pre-normalize DB backup (pass --no-backup to skip)...")
				if bkPath, err := st.Backup(cfg.BackupsDir, "pre-normalize"); err != nil {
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

			const maxPrintedEvents = 25
			var printedEvents atomic.Int64

			norm, err := normalizer.New(st, normalizer.Options{
				PoolDir:        cfg.PoolDir,
				BlogIDs:        config.BlogIDs(sites),
				SourceType:     sourceType,
				AllowExt:       allowExt,
				PassthroughExt: passthroughExt,
				Quality:        quality,
				Concurrency:    concurrency,
				MaxDecodeMP:    maxDecodeMP,
				Limit:          limit,
				DryRun:         dryRun,
				QuarantineDir:  quarantineDir,
				HEICTool:       heicTool,
				ReportPath:     reportPath,
				ProgressFn: func(s normalizer.Stats) {
					tag := "normalize"
					if s.DryRun {
						tag = "normalize:dry-run"
					}
					fmt.Fprintf(cmd.ErrOrStderr(),
						"[%s] candidates=%d renamed=%d transcoded=%d skipped=%d errors=%d elapsed=%s\n",
						tag, s.Candidates, s.Renamed, s.Transcoded, s.Skipped, s.Errors, s.Elapsed.Round(time.Second))
				},
				EventFn: func(ev normalizer.Event) {
					if asJSON {
						return
					}
					if ev.Action != normalizer.ActionSkip && ev.Action != normalizer.ActionError {
						return
					}
					n := printedEvents.Add(1)
					if n <= maxPrintedEvents {
						fmt.Fprintf(cmd.ErrOrStderr(),
							"[normalize] %s reason=%s format=%s remote_id=%s pool_rel=%s detail=%q\n",
							strings.ToUpper(ev.Action), ev.Reason, ev.SniffedFormat, ev.RemoteID, ev.OldPoolRel, ev.Detail)
					} else if n == maxPrintedEvents+1 {
						hint := "pass --report normalize.csv to log all events"
						if reportPath != "" {
							hint = fmt.Sprintf("full list written to %s", reportPath)
						}
						fmt.Fprintf(cmd.ErrOrStderr(),
							"[normalize] ... suppressing further console skip/error lines (%s)\n", hint)
					}
				},
			})
			if err != nil {
				return err
			}

			stats, runErr := norm.Run(cmd.Context())
			if errors.Is(runErr, context.Canceled) {
				fmt.Fprintln(cmd.ErrOrStderr(), "interrupted: partial normalization results preserved cleanly")
			}

			if runErr == nil || stats.Candidates > 0 || errors.Is(runErr, context.Canceled) {
				if asJSON {
					enc := json.NewEncoder(cmd.OutOrStdout())
					enc.SetIndent("", "  ")
					if encErr := enc.Encode(stats); encErr != nil {
						return encErr
					}
				} else {
					printNormalizeSummary(cmd, stats, reportPath)
				}
			}

			if errors.Is(runErr, context.Canceled) {
				return fmt.Errorf("normalization interrupted after %d candidate(s)", stats.Candidates)
			}
			return runErr
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Filter by site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Filter by rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&sourceType, "source-type", "", "Filter by asset source_type (e.g. photo, avatar)")
	f.StringVar(&allowExt, "allow-ext", cfg.VIPAllowExt, "VIP-allowed image extension CSV to leave untouched (ARCXP_MEDIA_VIP_ALLOW_EXT)")
	f.StringVar(&passthroughExt, "passthrough-ext", normalizer.DefaultPassthroughExt, "Non-image extensions to leave untouched (e.g. mp4)")
	f.IntVar(&quality, "quality", normalizer.DefaultQuality, "JPEG encoding quality (1-100) for transcoded images")
	f.IntVar(&concurrency, "concurrency", 0, "Concurrent normalization workers (0 = auto, up to 4)")
	f.IntVar(&maxDecodeMP, "max-decode-mp", normalizer.DefaultMaxDecodeMP, "Skip transcoding images above N megapixels (0 = unlimited)")
	f.IntVar(&limit, "limit", 0, "Maximum candidate assets to process (0 = unlimited)")
	f.BoolVar(&dryRun, "dry-run", false, "Inspect magic bytes and report planned actions without mutating disk or DB")
	f.StringVar(&quarantineDir, "quarantine-dir", "", "Optional directory to archive replaced original files instead of deleting them")
	f.StringVar(&heicTool, "heic-tool", "auto", "External HEIC converter: auto, heif-convert, magick, convert, ffmpeg, or none")
	f.StringVar(&reportPath, "report", "", "Write CSV report of all processed/skipped candidates to this path")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON summary")
	f.BoolVar(&noBackup, "no-backup", false, "Skip automatic pre-normalize SQLite snapshot")
	f.IntVar(&keepBackups, "keep-backups", cfg.KeepBackups, "Number of SQLite snapshots to retain (0 = unlimited) (ARCXP_MEDIA_KEEP_BACKUPS)")

	rootCmd.AddCommand(cmd)
}

func printNormalizeSummary(cmd *cobra.Command, s normalizer.Stats, reportPath string) {
	out := cmd.OutOrStdout()
	mode := "apply"
	if s.DryRun {
		mode = "dry-run"
	}
	heic := s.HEICTool
	if heic == "" {
		heic = "none"
	}
	fmt.Fprintf(out, "normalize summary (mode=%s, heic_tool=%s, %s):\n", mode, heic, s.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(out, "  candidates=%d  renamed=%d  transcoded=%d  skipped=%d  errors=%d  placements_updated=%d\n",
		s.Candidates, s.Renamed, s.Transcoded, s.Skipped, s.Errors, s.PlacementsUpdated)
	if s.Skipped > 0 {
		fmt.Fprintf(out, "  skipped breakdown: non_image=%d  already_packed=%d  collision=%d  no_heic_tool=%d  missing=%d  unsupported=%d\n",
			s.SkippedNonImage, s.SkippedPacked, s.SkippedCollision, s.SkippedNoHEICTool, s.SkippedMissing, s.SkippedUnsupported)
	}
	if reportPath != "" {
		fmt.Fprintf(out, "  report: %s\n", reportPath)
	}
}
