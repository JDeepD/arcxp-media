package cmd

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/config"
)

func init() {
	var (
		siteArg  string
		batchArg string
		asJSON   bool
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show migration dashboard across pool assets, per-site placements, skips, and VIP chunks",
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

			sum, err := st.GetStatus(config.BlogIDs(sites))
			if err != nil {
				return err
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(sum)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Canonical Pool Assets (unique):\n")
			if sum.UniqueAssetsRewritten > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "  total=%d  pending=%d  in_progress=%d  completed=%d  failed=%d  rewritten=%d  pool_size=%s\n\n",
					sum.UniqueAssetsTotal, sum.UniqueAssetsPending, sum.UniqueAssetsInProg,
					sum.UniqueAssetsCompleted, sum.UniqueAssetsFailed, sum.UniqueAssetsRewritten, formatBytes(sum.PoolBytes))
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "  total=%d  pending=%d  in_progress=%d  completed=%d  failed=%d  pool_size=%s\n\n",
					sum.UniqueAssetsTotal, sum.UniqueAssetsPending, sum.UniqueAssetsInProg,
					sum.UniqueAssetsCompleted, sum.UniqueAssetsFailed, formatBytes(sum.PoolBytes))
			}

			if len(sum.Sites) > 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "Per-Site Placements & Chunks:")
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "BLOG\tSITE\tSLUG\tTOTAL\tPENDING\tDL_OK\tDL_FAIL\tTO_PACK\tPACKED\tSKIPPED\tCHUNKS(P/I/F)\tBYTES")
				for _, s := range sum.Sites {
					name := s.SiteSlug
					if info, ok := reg.ByID(s.BlogID); ok {
						name = info.Name
					}
					fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d/%d/%d\t%s\n",
						s.BlogID, name, s.SiteSlug, s.PlacementsTotal,
						s.AssetsPending, s.AssetsCompleted, s.AssetsFailed,
						s.PlacementsReady, s.PlacementsPacked, s.PlacementsSkip,
						s.ChunksPacked, s.ChunksImported, s.ChunksFailed,
						formatBytes(s.TotalBytes))
				}
				_ = tw.Flush()
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "No site placements seeded yet.")
			}

			if len(sum.SkippedReasons) > 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "\nSkipped Placements:")
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "REASON\tCOUNT")
				for _, sk := range sum.SkippedReasons {
					fmt.Fprintf(tw, "%s\t%d\n", sk.Reason, sk.Count)
				}
				_ = tw.Flush()
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Filter by site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Filter by rollout batch: configured batch name from --sites-file, or all")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")

	rootCmd.AddCommand(cmd)
}
