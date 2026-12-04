package cmd

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
	"github.com/jdeepd/arcxp-media/internal/store"
)

func init() {
	var (
		siteArg  string
		batchArg string
		since    string
		outPath  string
	)

	cmd := &cobra.Command{
		Use:   "export-backfill",
		Short: "Export imported placements as NDJSON[.gz] for WordPress stub backfill",
		Long: `Streams (blog_id, site_slug, wp_post_id, remote_id, dest_rel, file_size, width, height, mime_type, chunk_name, imported_at)
for every placement whose chunk has been imported into WordPress VIP.

Feed the output into a WP-CLI backfill command to clear _arc_media_stub and set
_wp_attachment_metadata (filesize, width, height) without touching disk or remote HEAD requests.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			sites, err := reg.ResolveTargets(siteArg, batchArg)
			if err != nil {
				return err
			}

			normSince, err := store.NormalizeSinceUTC(since)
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

			enc := json.NewEncoder(w)
			count, err := st.StreamBackfillRows(config.BlogIDs(sites), normSince, func(row store.BackfillRow) error {
				return enc.Encode(row)
			})
			for _, fn := range closeFns {
				if cerr := fn(); cerr != nil && err == nil {
					err = cerr
				}
			}
			if err != nil {
				return err
			}

			if outPath != "" && outPath != "-" {
				fmt.Fprintf(cmd.ErrOrStderr(), "exported %d backfill rows -> %s\n", count, outPath)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Target site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Target rollout batch: configured batch name from --sites-file, or all")
	f.StringVar(&since, "since", "", "Only include chunks imported at or after this RFC3339 timestamp")
	f.StringVar(&outPath, "out", "-", "Output path (.ndjson, .ndjson.gz, or - for stdout)")

	rootCmd.AddCommand(cmd)
}
