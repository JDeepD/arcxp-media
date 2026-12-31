package cmd

import (
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/packer"
	"github.com/jdeepd/arcxp-media/internal/uploader"
)

func init() {
	var (
		siteArg          string
		batchArg         string
		fromPool         bool
		sizeMB           int
		maxFileMB        int
		maxFiles         int
		maxChunks        int
		maxTotalFiles    int
		compression      int
		allowExt         string
		extraExt         string
		allowAnyExt      bool
		reportSkipped    string
		vipApp           string
		vipBin           string
		urlBase          string
		force            bool
		overwrite        bool
		saveErrorLog     bool
		exportErrorsJSON bool
		extraArgs        []string
		maxRetries       int
		retryDelaySec    int
		importDelaySec   int
		retryFailed      bool
		continueOnError  bool
		keepZips         bool
		verifyURLBase    string
		verifySample     int
		verifyTimeoutSec int
		dryRun           bool
	)

	cmd := &cobra.Command{
		Use:   "upload",
		Short: "Pack and upload media to WordPress VIP one zip chunk at a time",
		Long: `Streams completed pool/ files into one VIP-compliant zip archive at a time
(bounded by --size-mb and/or --max-files), uploads each chunk via 'vip @<app> import media',
verifies 'Status: COMPLETED' (and optional HTTP HEAD spot-checks via --verify-url-base),
and deletes each local zip after confirmed import (unless --keep-zips is set).

Disk usage stays bounded to a single zip chunk at a time instead of pre-packing the full library.
Interrupted runs resume cleanly from existing packed chunks and unpacked placements.

Examples:
  # Smoke-test 10 images in a single zip directly from pool/ (Media Hub / blog 1)
  arcxp-media upload --from-pool --app my-app.production --max-files 10 --max-chunks 1

  # Upload 100 MB chunks from seeded placements for a rollout batch
  arcxp-media upload --app my-app.production --batch pilot --size-mb 100

  # Full rolling Media Hub upload (15 GB or 45,000 files per zip, verify 20 files per zip)
  arcxp-media upload --from-pool --app my-app.production --size-mb 15360 --max-files 45000 \
    --extra-ext mp4 --verify-url-base https://example.com/wp-content/uploads --verify-sample 20`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if sizeMB == 0 && maxFiles == 0 {
				return fmt.Errorf("either --size-mb or --max-files must be > 0")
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

			multisite := reg.IsMultisite()
			if len(sites) == 0 {
				seeded, err := st.ListSeededSites()
				if err != nil {
					return err
				}
				if len(seeded) > 0 && !fromPool {
					for _, ss := range seeded {
						s := config.Site{BlogID: ss.BlogID, Slug: ss.SiteSlug, Name: ss.SiteSlug}
						if known, ok := reg.ByID(ss.BlogID); ok {
							s = known
						}
						sites = append(sites, s)
						if ss.BlogID > 1 {
							multisite = true
						}
					}
				} else {
					sites = reg.All()
				}
			}

			started := time.Now()
			val := packer.NewValidator(maxFileMB, allowExt, extraExt, allowAnyExt)

			sum, err := uploader.Run(cmd.Context(), st, uploader.Options{
				PoolDir:          cfg.PoolDir,
				ZipsDir:          cfg.ZipsDir,
				LogsDir:          cfg.LogsDir,
				Sites:            sites,
				Multisite:        multisite,
				FromPool:         fromPool,
				ChunkSizeMB:      sizeMB,
				MaxFilesPerChunk: maxFiles,
				MaxChunks:        maxChunks,
				MaxTotalFiles:    maxTotalFiles,
				Compression:      compression,
				Validator:        val,
				VIPApp:           vipApp,
				VIPBin:           vipBin,
				URLBase:          urlBase,
				Force:            force,
				Overwrite:        overwrite,
				SaveErrorLog:     saveErrorLog,
				ExportErrorsJSON: exportErrorsJSON,
				ExtraArgs:        extraArgs,
				MaxRetries:       maxRetries,
				RetryDelay:       time.Duration(retryDelaySec) * time.Second,
				ImportDelay:      time.Duration(importDelaySec) * time.Second,
				RetryFailed:      retryFailed,
				ContinueOnError:  continueOnError,
				KeepZips:         keepZips,
				VerifyURLBase:    verifyURLBase,
				VerifySample:     verifySample,
				VerifyTimeout:    time.Duration(verifyTimeoutSec) * time.Second,
				DryRun:           dryRun,
				LogFn: func(format string, a ...any) {
					fmt.Fprintf(cmd.ErrOrStderr(), "[upload] "+format+"\n", a...)
				},
			})

			if sum.ChunksPacked > 0 || sum.ChunksResumed > 0 || sum.FilesSkipped > 0 || err == nil {
				fmt.Printf("upload summary (%s): packed=%d resumed=%d imported=%d failed=%d deleted=%d files=%d skipped=%d file_errors=%d data=%s\n",
					time.Since(started).Round(time.Millisecond),
					sum.ChunksPacked, sum.ChunksResumed, sum.ChunksImported, sum.ChunksFailed, sum.ChunksDeleted,
					sum.FilesPacked, sum.FilesSkipped, sum.FilesFailed, formatBytes(sum.BytesPacked))
				if sum.VerifyChecked > 0 {
					fmt.Printf("verify summary: checked=%d ok=%d failed=%d\n",
						sum.VerifyChecked, sum.VerifyOK, sum.VerifyFailed)
				}
				if sum.ChunksPacked == 0 && sum.ChunksResumed == 0 && sum.FilesSkipped == 0 && err == nil && !fromPool {
					fmt.Fprintln(cmd.ErrOrStderr(), "[upload] nothing to upload (seed placements first with 'arcxp-media seed', or pass --from-pool to upload completed pool assets directly)")
				}
			}

			if sum.FilesSkipped > 0 {
				keys := make([]string, 0, len(sum.SkipReasons))
				for k := range sum.SkipReasons {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				fmt.Println("skipped breakdown:")
				for _, k := range keys {
					fmt.Printf("  SKIPPED:%-32s %d\n", k, sum.SkipReasons[k])
				}
			}

			if reportSkipped != "" {
				n, repErr := packer.WriteSkippedCSV(st, config.BlogIDs(sites), reportSkipped)
				if repErr != nil {
					if err == nil {
						return repErr
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "[upload] warning: write skipped report %s: %v\n", reportSkipped, repErr)
				} else {
					fmt.Printf("skipped report written: %s (%d rows)\n", reportSkipped, n)
				}
			}

			return err
		},
	}

	f := cmd.Flags()
	// Targeting
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.BoolVar(&fromPool, "from-pool", false, "Upload completed pool assets directly into a single target site without pre-seeding placements")

	// Chunk sizing & run bounds
	f.IntVar(&sizeMB, "size-mb", cfg.ChunkSizeMB, "Target max zip chunk size in MB; 0 = unlimited when --max-files > 0 (ARCXP_MEDIA_CHUNK_SIZE_MB)")
	f.IntVar(&maxFiles, "max-files", 0, "Max files/images per zip chunk (0 = unlimited)")
	f.IntVar(&maxChunks, "max-chunks", 0, "Max total zip chunks to upload in this run (0 = unlimited)")
	f.IntVar(&maxTotalFiles, "max-total-files", 0, "Max total files/images to pack and upload across all chunks (0 = unlimited)")
	f.IntVar(&compression, "compression", 0, "Zip compression: 0 = Store (recommended for images), 1 = Deflate")
	f.IntVar(&maxFileMB, "max-file-mb", cfg.MaxFileMB, "Max single file size in MB (ARCXP_MEDIA_MAX_FILE_MB)")
	f.StringVar(&allowExt, "allow-ext", cfg.VIPAllowExt, "Strict VIP extension allowlist CSV (ARCXP_MEDIA_VIP_ALLOW_EXT)")
	f.StringVar(&extraExt, "extra-ext", "", "Extra extensions to append to the allowlist (e.g. mp4)")
	f.BoolVar(&allowAnyExt, "allow-any-ext", false, "Allow any file with a dot extension (disables strict allowlist)")
	f.StringVar(&reportSkipped, "report-skipped", "", "Write all SKIPPED:* placements to this CSV path")

	// VIP import execution
	f.StringVar(&vipApp, "app", cfg.VIPApp, "WordPress VIP app.env (e.g. my-app.production) (ARCXP_MEDIA_VIP_APP)")
	f.StringVar(&vipBin, "vip-bin", cfg.VIPBin, "Path to vip CLI binary (ARCXP_MEDIA_VIP_BIN)")
	f.StringVar(&urlBase, "url-base", cfg.VIPURLBase, "Optional public HTTPS base URL serving zips (empty = local file path) (ARCXP_MEDIA_VIP_URL_BASE)")
	f.BoolVar(&force, "force", true, "Pass --force to vip import media to skip interactive confirmation")
	f.BoolVar(&overwrite, "overwrite", false, "Pass --overwriteExistingFiles to vip import media")
	f.BoolVar(&saveErrorLog, "save-error-log", true, "Pass --saveErrorLog to vip import media")
	f.BoolVar(&exportErrorsJSON, "export-errors-json", true, "Pass --exportFileErrorsToJson to vip import media")
	f.StringArrayVar(&extraArgs, "extra-arg", nil, "Extra argument passed verbatim to vip import media (repeatable)")
	f.IntVar(&maxRetries, "max-retries", cfg.ImportMaxRetries, "Max retries per chunk (ARCXP_MEDIA_IMPORT_MAX_RETRIES)")
	f.IntVar(&retryDelaySec, "retry-delay", cfg.ImportRetryDelay, "Delay in seconds before retrying a failed chunk (ARCXP_MEDIA_IMPORT_RETRY_DELAY_SEC)")
	f.IntVar(&importDelaySec, "import-delay", cfg.ImportDelayBetween, "Cooldown seconds between successful chunks (ARCXP_MEDIA_IMPORT_DELAY_SEC)")
	f.BoolVar(&retryFailed, "retry-failed", false, "Retry previously failed/importing chunks before packing new ones")
	f.BoolVar(&continueOnError, "continue-on-error", false, "Continue uploading remaining chunks when a chunk fails")
	f.BoolVar(&keepZips, "keep-zips", false, "Keep local .zip archives after confirmed VIP import instead of deleting them")

	// Post-upload verification & dry-run
	f.StringVar(&verifyURLBase, "verify-url-base", "", "Optional VIP uploads base URL (e.g. https://example.com/wp-content/uploads) to spot-check files via HTTP HEAD before deleting each zip")
	f.IntVar(&verifySample, "verify-sample", 0, "Files per chunk to HTTP HEAD check when --verify-url-base is set (default 10 when --verify-url-base is non-empty)")
	f.IntVar(&verifyTimeoutSec, "verify-timeout", 15, "Timeout in seconds per HTTP HEAD verification request")
	f.BoolVar(&dryRun, "dry-run", false, "Plan chunks and print vip commands without creating zips or modifying media.db")

	rootCmd.AddCommand(cmd)
}
