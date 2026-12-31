package cmd

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/importer"
)

func init() {
	var (
		vipApp            string
		vipBin            string
		urlBase           string
		siteArg           string
		batchArg          string
		chunkName         string
		force             bool
		overwrite         bool
		saveErrorLog      bool
		exportErrorsJSON  bool
		extraArgs         []string
		maxRetries        int
		retryDelaySec     int
		importDelaySec    int
		retryFailed       bool
		continueOnError   bool
		deleteAfterImport bool
		dryRun            bool
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Sequentially import packed zip chunks into WordPress VIP",
		Long: `Runs 'vip @<app> import media <archive>' sequentially under an exclusive flock
so only one media import runs against WordPress VIP at a time.

Tracks per-chunk status, attempts, error logs, and import timestamps in media.db.`,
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

			started := time.Now()
			sum, err := importer.Run(cmd.Context(), st, importer.Options{
				VIPApp:            vipApp,
				VIPBin:            vipBin,
				URLBase:           urlBase,
				LogsDir:           cfg.LogsDir,
				BlogIDs:           config.BlogIDs(sites),
				ChunkName:         chunkName,
				Force:             force,
				Overwrite:         overwrite,
				SaveErrorLog:      saveErrorLog,
				ExportErrorsJSON:  exportErrorsJSON,
				ExtraArgs:         extraArgs,
				MaxRetries:        maxRetries,
				RetryDelay:        time.Duration(retryDelaySec) * time.Second,
				ImportDelay:       time.Duration(importDelaySec) * time.Second,
				RetryFailed:       retryFailed,
				ContinueOnError:   continueOnError,
				DeleteAfterImport: deleteAfterImport,
				DryRun:            dryRun,
				LogFn: func(format string, a ...any) {
					fmt.Fprintf(cmd.ErrOrStderr(), "[import] "+format+"\n", a...)
				},
			})
			if sum.ChunksTargeted > 0 || err == nil {
				fmt.Printf("import summary (%s): targeted=%d imported=%d failed=%d deleted=%d file_errors=%d\n",
					time.Since(started).Round(time.Millisecond),
					sum.ChunksTargeted, sum.ChunksImported, sum.ChunksFailed, sum.ChunksDeleted, sum.FilesFailed)
			}
			if err != nil {
				return err
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&vipApp, "app", cfg.VIPApp, "WordPress VIP app.env (e.g. my-app.production) (ARCXP_MEDIA_VIP_APP)")
	f.StringVar(&vipBin, "vip-bin", cfg.VIPBin, "Path to vip CLI binary (ARCXP_MEDIA_VIP_BIN)")
	f.StringVar(&urlBase, "url-base", cfg.VIPURLBase, "Optional public HTTPS base URL serving zips (empty = local file path) (ARCXP_MEDIA_VIP_URL_BASE)")
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&chunkName, "chunk", "", "Import one specific chunk name (e.g. chunk_0001.zip or site02_blog_chunk_0001.zip)")
	f.BoolVar(&force, "force", true, "Pass --force to vip import media to skip interactive confirmation")
	f.BoolVar(&overwrite, "overwrite", false, "Pass --overwriteExistingFiles to vip import media")
	f.BoolVar(&saveErrorLog, "save-error-log", true, "Pass --saveErrorLog to vip import media")
	f.BoolVar(&exportErrorsJSON, "export-errors-json", true, "Pass --exportFileErrorsToJson to vip import media")
	f.StringArrayVar(&extraArgs, "extra-arg", nil, "Extra argument passed verbatim to vip import media (repeatable)")
	f.IntVar(&maxRetries, "max-retries", cfg.ImportMaxRetries, "Max retries per chunk (ARCXP_MEDIA_IMPORT_MAX_RETRIES)")
	f.IntVar(&retryDelaySec, "retry-delay", cfg.ImportRetryDelay, "Delay in seconds before retrying a failed chunk (ARCXP_MEDIA_IMPORT_RETRY_DELAY_SEC)")
	f.IntVar(&importDelaySec, "import-delay", cfg.ImportDelayBetween, "Cooldown seconds between successful chunks (ARCXP_MEDIA_IMPORT_DELAY_SEC)")
	f.BoolVar(&retryFailed, "retry-failed", false, "Include chunks in failed/importing state")
	f.BoolVar(&continueOnError, "continue-on-error", false, "Continue importing remaining chunks when a chunk fails")
	f.BoolVar(&deleteAfterImport, "delete-after-import", false, "Delete local .zip archive after confirmed VIP import")
	f.BoolVar(&dryRun, "dry-run", false, "Print vip commands without running or modifying DB")

	rootCmd.AddCommand(cmd)
}
