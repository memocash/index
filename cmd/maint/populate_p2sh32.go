package maint

import (
	"log"

	"github.com/memocash/index/node/act/maint"
	"github.com/spf13/cobra"
)

var populateP2sh32Cmd = &cobra.Command{
	Use:   "populate-p2sh32",
	Short: "Backfill addr_seen_tx rows for P2SH32 outputs and their spends",
	Run: func(c *cobra.Command, args []string) {
		restart, _ := c.Flags().GetBool(FlagRestart)
		populate := maint.NewPopulateP2sh32(c.Context())
		populate.DryRun, _ = c.Flags().GetBool(FlagDryRun)
		log.Printf("Starting populate p2sh32 (dry run: %t)...\n", populate.DryRun)
		if err := populate.Populate(restart); err != nil {
			log.Fatalf("error populate p2sh32; %v", err)
		}
		log.Printf("Populate p2sh32 completed. Checked: %d, p2sh32 outputs: %d, spends: %d, rows saved: %d.\n",
			populate.Checked, populate.Found, populate.Spends, populate.Saved)
	},
}
