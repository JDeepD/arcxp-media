package cmd

import (
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/packer"
)

func init() {
	var (
		siteArg       string
		batchArg      string
		sizeMB        int
		maxFileMB     int
		maxFiles      int
		maxChunks     int
		maxTotalFiles int
		compression   int
		jobs          int
		fromPool      bool
		allowExt      string
		extraExt      string
		allowAnyExt   bool
		dryRun        bool
		reportSkipped string
	)

	cmd := &cobra.Command{
		Use:   "pack",
		Short: "Stream completed pool/ files into VIP-compliant store-only zip chunks",
		Long: `Packs completed, unpacked placements per site directly from pool/ into
store-only zip archives (uploads/[sites/<blog_id>/]...) with no intermediate staging copy.

Enforces WordPress VIP Media Import rules by default (path <= 255 chars, file <= max-file-mb,
no hidden path segments, strict extension allowlist). Non-compliant files are never renamed
or normalized; they are marked SKIPPED:<reason> and can be exported with --report-skipped.`,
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

			if sizeMB == 0 && maxFiles == 0 {
				return fmt.Errorf("either --size-mb or --max-files must be > 0")
			}

			multisite := reg.IsMultisite()
			if len(sites) == 0 {
				// Use any sites present in placements (falling back to registry), so
				// multisite manifests pack cleanly even without --sites-file.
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

			sum, err := packer.Pack(cmd.Context(), st, packer.Options{
				PoolDir:          cfg.PoolDir,
				ZipsDir:          cfg.ZipsDir,
				Sites:            sites,
				ChunkSizeMB:      sizeMB,
				MaxFilesPerChunk: maxFiles,
				MaxChunks:        maxChunks,
				MaxTotalFiles:    maxTotalFiles,
				Compression:      compression,
				Jobs:             jobs,
				Multisite:        multisite,
				FromPool:         fromPool,
				DryRun:           dryRun,
				Validator:        val,
				LogFn: func(format string, a ...any) {
					fmt.Fprintf(cmd.ErrOrStderr(), "[pack] "+format+"\n", a...)
				},
			})
			if err != nil {
				return err
			}

			fmt.Printf("pack summary (%s): chunks=%d files=%d skipped=%d data=%s\n",
				time.Since(started).Round(time.Millisecond),
				sum.ChunksPacked, sum.FilesPacked, sum.FilesSkipped, formatBytes(sum.BytesPacked))

			if sum.FilesSkipped > 0 {
				totals := make(map[string]int64)
				for _, sr := range sum.Sites {
					for reason, cnt := range sr.SkipReasons {
						totals[reason] += cnt
					}
				}
				keys := make([]string, 0, len(totals))
				for k := range totals {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				fmt.Println("skipped breakdown:")
				for _, k := range keys {
					fmt.Printf("  SKIPPED:%-32s %d\n", k, totals[k])
				}
			}

			if reportSkipped != "" {
				n, err := packer.WriteSkippedCSV(st, config.BlogIDs(sites), reportSkipped)
				if err != nil {
					return err
				}
				fmt.Printf("skipped report written: %s (%d rows)\n", reportSkipped, n)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.IntVar(&sizeMB, "size-mb", cfg.ChunkSizeMB, "Target max zip chunk size in MB; 0 = unlimited when --max-files > 0 (ARCXP_MEDIA_CHUNK_SIZE_MB)")
	f.IntVar(&maxFileMB, "max-file-mb", cfg.MaxFileMB, "Max single file size in MB (ARCXP_MEDIA_MAX_FILE_MB)")
	f.IntVar(&maxFiles, "max-files", 0, "Optional max files per zip chunk (0 = unlimited)")
	f.IntVar(&maxChunks, "max-chunks", 0, "Optional max total zip chunks to pack in this run (0 = unlimited)")
	f.IntVar(&maxTotalFiles, "max-total-files", 0, "Optional max total files to pack in this run (0 = unlimited)")
	f.IntVar(&compression, "compression", 0, "Zip compression: 0 = Store (recommended for images), 1 = Deflate")
	f.IntVar(&jobs, "jobs", cfg.PackJobs, "Max sites to pack concurrently (ARCXP_MEDIA_PACK_JOBS)")
	f.BoolVar(&fromPool, "from-pool", false, "Pack completed pool assets directly into a single target site without pre-seeding placements")
	f.StringVar(&allowExt, "allow-ext", cfg.VIPAllowExt, "Strict VIP extension allowlist CSV (ARCXP_MEDIA_VIP_ALLOW_EXT)")
	f.StringVar(&extraExt, "extra-ext", "", "Extra extensions to append to the allowlist (e.g. jfif,pdf)")
	f.BoolVar(&allowAnyExt, "allow-any-ext", false, "Allow any file with a dot extension (disables strict allowlist)")
	f.BoolVar(&dryRun, "dry-run", false, "Plan chunks and validate VIP rules without writing zips or updating DB")
	f.StringVar(&reportSkipped, "report-skipped", "", "Write all SKIPPED:* placements to this CSV path")

	rootCmd.AddCommand(cmd)
}
