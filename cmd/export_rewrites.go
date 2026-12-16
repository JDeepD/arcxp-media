package cmd

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func init() {
	var (
		siteArg  string
		batchArg string
		action   string
		since    string
		format   string
		outPath  string
	)

	cmd := &cobra.Command{
		Use:   "export-rewrites",
		Short: "Export normalized asset path rewrites as NDJSON[.gz] or CSV[.gz]",
		Long: `Streams all rows recorded in the asset_rewrites audit table
(remote_id, old_pool_rel, new_pool_rel, action, old_mime, new_mime, old_size,
new_size, old_etag, width, height, normalized_at).

Use for client/audit records or to feed a WordPress repair script for any stubs
migrated before adopting the deterministic .jpg extension convention.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			sites, err := reg.ResolveTargets(siteArg, batchArg)
			if err != nil {
				return err
			}

			normAction := strings.ToLower(strings.TrimSpace(action))
			if normAction != "" && normAction != "rename" && normAction != "transcode" {
				return fmt.Errorf("invalid --action %q (valid: rename, transcode)", action)
			}

			normSince, err := store.NormalizeSinceUTC(since)
			if err != nil {
				return err
			}

			outFmt, err := resolveRewriteExportFormat(format, outPath)
			if err != nil {
				return err
			}

			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			var baseWriter io.Writer = cmd.OutOrStdout()
			var closeFns []func() error

			if outPath != "" && outPath != "-" {
				if dir := filepath.Dir(outPath); dir != "" && dir != "." {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						return err
					}
				}
				f, err := os.Create(outPath)
				if err != nil {
					return fmt.Errorf("create output %q: %w", outPath, err)
				}
				baseWriter = f
				closeFns = append(closeFns, f.Close)
			}

			bw := bufio.NewWriterSize(baseWriter, 256*1024)
			var w io.Writer = bw
			if strings.HasSuffix(strings.ToLower(outPath), ".gz") {
				gz := gzip.NewWriter(bw)
				w = gz
				closeFns = append([]func() error{gz.Close, bw.Flush}, closeFns...)
			} else {
				closeFns = append([]func() error{bw.Flush}, closeFns...)
			}

			var count int64
			var streamErr error

			if outFmt == "csv" {
				cw := csv.NewWriter(w)
				if err := cw.Write([]string{
					"remote_id", "old_pool_rel", "new_pool_rel", "action",
					"old_mime", "new_mime", "old_size", "new_size",
					"old_etag", "width", "height", "normalized_at",
				}); err != nil {
					streamErr = err
				} else {
					count, streamErr = st.StreamAssetRewrites(config.BlogIDs(sites), normAction, normSince, func(r store.AssetRewrite) error {
						return cw.Write([]string{
							r.RemoteID,
							r.OldPoolRel,
							r.NewPoolRel,
							r.Action,
							r.OldMime,
							r.NewMime,
							strconv.FormatInt(r.OldSize, 10),
							strconv.FormatInt(r.NewSize, 10),
							r.OldETag,
							strconv.Itoa(r.Width),
							strconv.Itoa(r.Height),
							r.NormalizedAt,
						})
					})
					cw.Flush()
					if err := cw.Error(); err != nil && streamErr == nil {
						streamErr = err
					}
				}
			} else {
				enc := json.NewEncoder(w)
				count, streamErr = st.StreamAssetRewrites(config.BlogIDs(sites), normAction, normSince, func(r store.AssetRewrite) error {
					return enc.Encode(r)
				})
			}

			for _, fn := range closeFns {
				if cerr := fn(); cerr != nil && streamErr == nil {
					streamErr = cerr
				}
			}
			if streamErr != nil {
				return streamErr
			}

			if outPath != "" && outPath != "-" {
				fmt.Fprintf(cmd.ErrOrStderr(), "exported %d rewrite rows (%s) -> %s\n", count, outFmt, outPath)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&action, "action", "", "Filter by rewrite action: rename or transcode")
	f.StringVar(&since, "since", "", "Only include rewrites normalized at or after this RFC3339 or YYYY-MM-DD timestamp")
	f.StringVar(&format, "format", "auto", "Output format: auto (infer from --out extension), ndjson, or csv")
	f.StringVar(&outPath, "out", "-", "Output path (.ndjson, .ndjson.gz, .csv, .csv.gz, or - for stdout)")

	rootCmd.AddCommand(cmd)
}

func resolveRewriteExportFormat(rawFormat, outPath string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(rawFormat))
	switch f {
	case "", "auto":
		low := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(outPath), ".gz"))
		if strings.HasSuffix(low, ".csv") {
			return "csv", nil
		}
		return "ndjson", nil
	case "ndjson", "jsonl", "json":
		return "ndjson", nil
	case "csv":
		return "csv", nil
	default:
		return "", fmt.Errorf("invalid --format %q (valid: auto, ndjson, csv)", rawFormat)
	}
}
