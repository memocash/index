package maint

import (
	"time"

	"github.com/spf13/cobra"
)

const (
	FlagVerbose      = "verbose"
	FlagDelete       = "delete"
	FlagRestart      = "restart"
	FlagDryRun       = "dry-run"
	FlagHeight       = "height"
	FlagSave         = "save"
	FlagDoubleSpends = "double-spends"
	FlagVerify       = "verify"
	FlagRemoveStrays = "remove-strays"
)

var maintCommand = &cobra.Command{
	Use: "maint",
}

func GetCommand() *cobra.Command {
	checkFollowsCmd.Flags().BoolP(FlagDelete, "", false, "Delete items")
	populateP2shDirectCmd.Flags().BoolP(FlagRestart, "", false, "Restart from beginning")
	populateAddrOutputsCmd.Flags().BoolP(FlagRestart, "", false, "Restart from beginning")
	populateAddrInputsCmd.Flags().BoolP(FlagRestart, "", false, "Restart from beginning")
	populateP2sh32Cmd.Flags().BoolP(FlagRestart, "", false, "Restart from beginning")
	populateP2sh32Cmd.Flags().Bool(FlagRemoveStrays, false, "Remove stray P2SH20 rows of P2SH32 spends instead of writing rows")
	populateP2sh32Cmd.Flags().Bool(FlagDryRun, false, "Only count; write, remove and checkpoint nothing")
	auditAddrCmd.Flags().Int64(FlagStart, -1, "Start height; default resumes after the last completed height")
	auditAddrCmd.Flags().Int64(FlagEnd, -1, "End height, inclusive; default is the tip")
	auditAddrCmd.Flags().Duration(FlagGrace, 10*time.Minute, "Do not judge rows of txs seen more recently than this")
	auditAddrCmd.Flags().Bool(FlagDryRun, false, "Report only; write no rows and do not move the checkpoint")
	auditAddrCmd.Flags().Bool(FlagP2pkh, false, "Also audit P2PKH rows")
	backfillCmd.Flags().Int64(FlagStart, 0, "Start height (required)")
	backfillCmd.Flags().Int64(FlagEnd, 0, "End height (required)")
	backfillCmd.MarkFlagRequired(FlagStart)
	backfillCmd.MarkFlagRequired(FlagEnd)
	checkOrphansCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	checkOrphansCmd.Flags().Bool(FlagSave, false, "Save height duplicate records to database")
	listHeightDuplicatesCmd.Flags().Bool(FlagDoubleSpends, false, "Check for double spends in duplicate blocks")
	deleteBlocksCmd.Flags().Int64(FlagStart, 0, "Start height (required)")
	deleteBlocksCmd.MarkFlagRequired(FlagStart)
	deleteBlocksCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	deleteBlocksCmd.Flags().Bool(FlagDryRun, false, "Show what would be deleted without deleting")
	setBlockHeightCmd.Flags().Int64(FlagHeight, 0, "Block height to set (required)")
	setBlockHeightCmd.MarkFlagRequired(FlagHeight)
	purgeHeightIndexCmd.Flags().Int64(FlagStart, 0, "Start height (required)")
	purgeHeightIndexCmd.MarkFlagRequired(FlagStart)
	purgeHeightIndexCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	purgeHeightIndexCmd.Flags().Bool(FlagDryRun, false, "Show what would be deleted without deleting")
	purgeHeightIndexCmd.Flags().Bool(FlagVerify, true, "Only delete a mapping when the block also exists at a lower height (safe; disable with --verify=false)")
	populateOpReturnsCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	slpValiditySweepCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	slpValidityBackfillCmd.Flags().BoolP(FlagVerbose, "v", false, "Print progress")
	maintCommand.AddCommand(
		compactCmd,
		populateOpReturnsCmd,
		queueProfileCmd,
		checkFollowsCmd,
		populateP2shCmd,
		populateP2shDirectCmd,
		populateAddrOutputsCmd,
		populateAddrInputsCmd,
		populateP2sh32Cmd,
		auditAddrCmd,
		populateSeenPostsCmd,
		populateLinkRequestParentsCmd,
		doubleSpendCmd,
		randomDoubleSpendCmd,
		rescanHeadersCmd,
		backfillCmd,
		checkOrphansCmd,
		listHeightDuplicatesCmd,
		deleteBlocksCmd,
		setBlockHeightCmd,
		purgeHeightIndexCmd,
		slpValiditySweepCmd,
		slpValidityBackfillCmd,
	)
	return maintCommand
}
