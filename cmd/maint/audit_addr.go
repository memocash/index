package maint

import (
	"log"
	"os"

	"github.com/memocash/index/node/act/maint"
	"github.com/spf13/cobra"
)

const (
	FlagGrace = "grace"
	FlagP2pkh = "p2pkh"
)

var auditAddrCmd = &cobra.Command{
	Use: "audit-addr",
	Short: "Audit address histories against the saver's rule: report every addr_seen_tx row that should exist " +
		"and does not, and write it. Exits 1 if anything was found.",
	Long: "Walks confirmed blocks by height and checks that each tx's address rows exist (P2SH rows only, " +
		"unless --p2pkh). A healthy index has no findings: each one is logged as an ADDR AUDIT FINDING line " +
		"saying which row, which txs and which save should have written it, and is meant to be looked into. " +
		"Missing rows are written unless --dry-run.\n\n" +
		"With no --start it resumes after the last height an earlier resumed run completed and moves that " +
		"checkpoint forward, so it can run from cron (runs with and without --p2pkh keep separate checkpoints). Rows of txs seen within --grace are not judged; the " +
		"checkpoint stays before their block so the next run checks them. Do not run during the initial sync.",
	Run: func(c *cobra.Command, args []string) {
		start, _ := c.Flags().GetInt64(FlagStart)
		end, _ := c.Flags().GetInt64(FlagEnd)
		audit := maint.NewAuditAddr(c.Context())
		audit.DryRun, _ = c.Flags().GetBool(FlagDryRun)
		audit.IncludeP2pkh, _ = c.Flags().GetBool(FlagP2pkh)
		audit.Grace, _ = c.Flags().GetDuration(FlagGrace)
		log.Printf("Starting addr audit (start: %d, end: %d, grace: %s, dry run: %t, p2pkh: %t)...\n",
			start, end, audit.Grace, audit.DryRun, audit.IncludeP2pkh)
		if err := audit.Audit(start, end); err != nil {
			log.Fatalf("error audit addr; %v", err)
		}
		log.Printf("Addr audit completed: %s.\n", audit.Summary())
		if len(audit.Findings) > 0 || audit.Unseen > 0 || audit.Incomplete > 0 ||
			audit.IncompleteBlocks > 0 || audit.Gaps > 0 {
			log.Printf("Addr audit found problems: see the ADDR AUDIT lines above.\n")
			os.Exit(1)
		}
	},
}
