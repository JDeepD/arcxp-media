package cmd

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func init() {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "sites",
		Short: "List configured Arc XP WordPress blogs, slugs, domains, and rollout batches",
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			all := reg.All()
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(all)
			}

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "BLOG_ID\tSLUG\tSITE_NAME\tPROD_DOMAIN\tBATCH")
			for _, s := range all {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", s.BlogID, s.Slug, s.Name, s.ProdDomain, s.Batch)
			}
			return tw.Flush()
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON output")
	rootCmd.AddCommand(cmd)
}
