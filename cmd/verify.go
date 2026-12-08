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
	"github.com/jdeepd/arcxp-media/internal/verifier"
)

func init() {
	var (
		siteArg      string
		batchArg     string
		sourceType   string
		modeStr      string
		sample       int
		limit        int
		seed         int64
		concurrency  int
		maxDecodeMP  int
		requeue      bool
		maxRequeue   int
		reportPath   string
		asJSON       bool
		failOnIssues bool
	)

	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify downloaded pool/ files for existence, size, S3 ETag MD5, and image decode integrity",
		Long: `Verifies completed assets in pool/ against media.db with three selectable depths:
  - stat:   file exists on disk and exact byte size matches media.db (fast, inode-only)
  - hash:   (default) stat checks + streams bytes to verify MD5 matches S3/CloudFront ETag
  - decode: hash checks + full end-to-end pixel decode for JPEG, PNG, GIF, and WebP

Use --sample N for a fast random audit (uses direct rowid lookups for pool-wide
samples, or placement-driven sampling with --site/--batch), or leave --sample 0
to verify the full matching set.

With --requeue, files with unambiguous storage/transfer corruption (missing, 0-byte,
size mismatch, or MD5 mismatch) are quarantined, reset to pending in media.db under
both download and pack locks, and then removed so the next 'arcxp-media download'
run re-fetches them cleanly. Safety guards:
  - Refuses empty/missing pool directory and stops at --max-requeue (default 1000).
  - Skips assets with already-packed placements or shared pool_rel paths.
  - Never blindly requeues decode_failed assets (upstream-corrupt originals).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := verifier.ParseMode(modeStr)
			if err != nil {
				return err
			}
			if sample < 0 {
				return fmt.Errorf("--sample must be >= 0")
			}
			if limit < 0 {
				return fmt.Errorf("--limit must be >= 0")
			}
			if sample > 0 && limit > 0 {
				return fmt.Errorf("--sample and --limit are mutually exclusive")
			}
			if cmd.Flags().Changed("seed") && sample == 0 {
				return fmt.Errorf("--seed requires --sample > 0")
			}
			if maxDecodeMP < 0 {
				return fmt.Errorf("--max-decode-mp must be >= 0")
			}
			if maxRequeue < 0 {
				return fmt.Errorf("--max-requeue must be >= 0")
			}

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

			const maxPrintedIssues = 25
			var printedIssues atomic.Int64

			v := verifier.New(st, verifier.Options{
				PoolDir:     cfg.PoolDir,
				BlogIDs:     config.BlogIDs(sites),
				SourceType:  sourceType,
				Mode:        mode,
				Sample:      sample,
				Limit:       limit,
				Seed:        seed,
				Concurrency: concurrency,
				MaxDecodeMP: maxDecodeMP,
				Requeue:     requeue,
				MaxRequeue:  maxRequeue,
				ReportPath:  reportPath,
				ProgressFn: func(s verifier.Stats) {
					secs := s.Elapsed.Seconds()
					if secs < 0.001 {
						secs = 0.001
					}
					rateFiles := float64(s.Checked) / secs
					rateMB := (float64(s.BytesRead) / (1024 * 1024)) / secs
					fmt.Fprintf(cmd.ErrOrStderr(),
						"[verify:%s] checked=%d ok=%d issues=%d (missing=%d size=%d md5=%d decode=%d) read=%s rate=%.1f/s (%.2f MB/s) elapsed=%s\n",
						s.Mode, s.Checked, s.OK, s.TotalIssues(),
						s.Missing, s.SizeMismatch+s.EmptyFile, s.MD5Mismatch, s.DecodeFailed,
						formatBytes(s.BytesRead), rateFiles, rateMB, s.Elapsed.Round(time.Second))
				},
				IssueFn: func(iss verifier.Issue) {
					if asJSON {
						return
					}
					n := printedIssues.Add(1)
					if n <= maxPrintedIssues {
						reqTag := ""
						if iss.Requeued {
							reqTag = " [requeued]"
						}
						fmt.Fprintf(cmd.ErrOrStderr(),
							"[verify] ISSUE reason=%s remote_id=%s pool_rel=%s detail=%q%s\n",
							iss.Reason, iss.RemoteID, iss.PoolRel, iss.Detail, reqTag)
					} else if n == maxPrintedIssues+1 {
						hint := "pass --report issues.csv to log all issues"
						if reportPath != "" {
							hint = fmt.Sprintf("full list written to %s", reportPath)
						}
						fmt.Fprintf(cmd.ErrOrStderr(),
							"[verify] ... suppressing further console issue lines (%s)\n", hint)
					}
				},
			})

			stats, runErr := v.Run(cmd.Context())
			if errors.Is(runErr, context.Canceled) {
				fmt.Fprintln(cmd.ErrOrStderr(), "interrupted: partial verification results preserved cleanly")
			}

			// Always emit summary/JSON if verification actually started (even on interrupt or circuit-breaker abort).
			if runErr == nil || stats.Checked > 0 || errors.Is(runErr, context.Canceled) {
				if asJSON {
					enc := json.NewEncoder(cmd.OutOrStdout())
					enc.SetIndent("", "  ")
					if encErr := enc.Encode(stats); encErr != nil {
						return encErr
					}
				} else {
					printVerifySummary(cmd, stats, describeVerifyScope(sample, limit, siteArg, batchArg, sourceType), reportPath)
				}
			}

			if errors.Is(runErr, context.Canceled) {
				return fmt.Errorf("verification interrupted after %d file(s)", stats.Checked)
			}
			if runErr != nil {
				return runErr
			}

			if failOnIssues && stats.TotalIssues() > 0 {
				return fmt.Errorf("verification found %d issue(s) (transfer/storage=%d, decode=%d)",
					stats.TotalIssues(), stats.TransferCorruptionCount(), stats.DecodeFailed)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&modeStr, "mode", string(verifier.ModeHash), "Verification mode: stat, hash, or decode")
	f.IntVar(&sample, "sample", 0, "Verify N random completed assets instead of the full pool (0 = all)")
	f.IntVar(&limit, "limit", 0, "Maximum assets to verify in a full scan (0 = unlimited; mutually exclusive with --sample)")
	f.Int64Var(&seed, "seed", 0, "Optional RNG seed for reproducible --sample runs (requires --sample > 0)")
	f.IntVar(&concurrency, "concurrency", 0, "Concurrent verification workers (0 = auto: up to 16 for stat/hash, up to 4 for decode)")
	f.IntVar(&maxDecodeMP, "max-decode-mp", 50, "Skip full pixel decode above N megapixels in --mode decode (0 = unlimited)")
	f.StringVar(&siteArg, "site", "", "Filter by site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Filter by rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&sourceType, "source-type", "", "Filter by asset source_type (e.g. photo, avatar, resizer)")
	f.BoolVar(&requeue, "requeue", false, "Quarantine & remove corrupt pool files (empty/size/MD5 mismatch) and reset unpacked assets to pending")
	f.IntVar(&maxRequeue, "max-requeue", verifier.DefaultMaxRequeue, "Safety circuit breaker: max assets --requeue may reset before aborting (0 = unlimited)")
	f.StringVar(&reportPath, "report", "", "Write CSV report of all failed/corrupt assets to this path (overwrites existing file)")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON summary")
	f.BoolVar(&failOnIssues, "fail-on-issues", false, "Exit non-zero if any verification issues are found")

	rootCmd.AddCommand(cmd)
}

func describeVerifyScope(sample, limit int, siteArg, batchArg, sourceType string) string {
	var parts []string
	switch {
	case sample > 0:
		parts = append(parts, fmt.Sprintf("sample=%d", sample))
	case limit > 0:
		parts = append(parts, fmt.Sprintf("limit=%d", limit))
	}
	if siteArg != "" {
		parts = append(parts, "site="+siteArg)
	}
	if batchArg != "" {
		parts = append(parts, "batch="+batchArg)
	}
	if sourceType != "" {
		parts = append(parts, "type="+sourceType)
	}
	if len(parts) == 0 {
		return "full pool"
	}
	return strings.Join(parts, ", ")
}

func printVerifySummary(cmd *cobra.Command, s verifier.Stats, scope, reportPath string) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "verify summary (mode=%s, %s, %s):\n", s.Mode, scope, s.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(out, "  checked=%d  ok=%d (unverified=%d)  issues=%d  bytes_read=%s\n",
		s.Checked, s.OK, s.OKUnverified, s.TotalIssues(), formatBytes(s.BytesRead))

	if s.Mode == verifier.ModeHash || s.Mode == verifier.ModeDecode {
		fmt.Fprintf(out, "  md5: matched=%d  mismatch=%d  multipart_etag=%d  weak_etag=%d  missing_etag=%d\n",
			s.MD5Matched, s.MD5Mismatch, s.MultipartETag, s.WeakETag, s.MissingETag)
	}
	if s.Mode == verifier.ModeDecode {
		fmt.Fprintf(out, "  decode: ok=%d  failed=%d  unsupported=%d  skipped_non_image=%d  skipped_too_large=%d\n",
			s.DecodeOK, s.DecodeFailed, s.DecodeUnsupported, s.DecodeSkippedNonImage, s.DecodeSkippedTooLarge)
	}
	if s.TransferCorruptionCount() > 0 || s.Requeued > 0 || s.RequeueSkipped > 0 || s.RequeueErrors > 0 {
		fmt.Fprintf(out, "  storage: missing=%d  empty=%d  size_mismatch=%d  not_a_file=%d  unsafe_path=%d  read_error=%d\n",
			s.Missing, s.EmptyFile, s.SizeMismatch, s.NotFile, s.UnsafePath, s.ReadError)
	}
	if s.Requeued > 0 || s.RequeueSkipped > 0 || s.RequeueErrors > 0 {
		fmt.Fprintf(out, "  requeued=%d  requeue_skipped=%d  requeue_errors=%d\n",
			s.Requeued, s.RequeueSkipped, s.RequeueErrors)
	}
	if reportPath != "" {
		fmt.Fprintf(out, "  report: %s\n", reportPath)
	}
}
