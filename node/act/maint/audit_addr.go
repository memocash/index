package maint

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jchavannes/btcd/chaincfg/chainhash"
	"github.com/jchavannes/jgo/jutil"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/db/item/db"
	"github.com/memocash/index/node/obj/saver"
	"github.com/memocash/index/ref/dbi"
)

// AuditAddr checks address histories against the address saver's own rule.
// It walks confirmed blocks by height and, for each block's txs, works out
// the addr_seen_tx rows the saver writes for them (saver.Address.Rows: the
// tx's outputs, its P2SH spends through the outputs spent, and the spends of
// its P2SH outputs) and checks each row is there.
//
// It is an audit first: on a healthy index it finds nothing. A missing row
// means the saver's guarantee did not hold for some tx, so every finding is
// reported with what is needed to trace it (see AuditFinding), and the run
// is meant to end in someone looking into why. It also writes the missing
// rows, unless DryRun, with the keys the saver would have used.
//
// A row is not a finding when:
//   - it exists under another of the tx's seen times (a tx first saved twice
//     concurrently has two seen rows, and either may have dated it);
//   - its tx was seen within Grace of now: the tx's own save may still be in
//     flight. Such rows are counted as Recent, and a resumed audit does not
//     move its checkpoint past their block, so they are checked next time.
//
// The audit only vouches for what it could check. A tx whose chain rows are
// incomplete, a tx with no seen row, a block whose list of txs is not whole
// and a height with no block are reported
// and counted, and a resumed audit does not move its checkpoint past them
// either: once the data is there, the next run audits it.
//
// By default only P2SH rows are audited: those are the rows that depend on
// lookups between txs saved in parallel. Do not run it during the initial
// sync, where a tx's seen time is its block's time and Grace says nothing.
type AuditAddr struct {
	Context      context.Context
	DryRun       bool
	IncludeP2pkh bool
	Grace        time.Duration
	// Now is the time Grace is measured from; zero means the run's start.
	Now time.Time
	// Blocks, Txs and Rows are what was checked.
	Blocks int64
	Txs    int64
	Rows   int64
	// Recent is rows skipped as too recent to judge; Redated is rows found
	// under another of the tx's seen times; Unseen is confirmed txs with no
	// seen row at all (they cannot be audited, and should not exist).
	Recent  int64
	Redated int64
	Unseen  int64
	// Incomplete is confirmed txs whose chain rows do not rebuild to their
	// hash (a missing or inconsistent tx, input or output row). They cannot
	// be audited; like Unseen and Gaps they hold the checkpoint.
	Incomplete int64
	// IncompleteBlocks is blocks whose list of txs is not whole (an index
	// missing, none at all, fewer than the block is recorded to have, or a
	// tx listed under two indexes).
	// They hold the checkpoint too.
	IncompleteBlocks int64
	// Gaps is heights at or below the tip with no block recorded (other
	// than genesis, which never has one). A resumed audit does not move its
	// checkpoint past a gap.
	Gaps int64
	// Fixed is missing rows written.
	Fixed    int64
	Findings []AuditFinding
	// reported holds the rows already reported this run: a missing spend
	// row is met from its output's block and from its own.
	reported map[addrTxKey]bool
	// recent likewise, for the Recent count.
	recent map[addrTxKey]bool
}

// AuditFinding is a row the saver should have written and did not.
type AuditFinding struct {
	Row saver.AddressRow
	// Height and BlockHash are the block being audited when it was found:
	// the block of the filed tx, or for a spend found from its output
	// (saver.AddressRowSpender) the block of the output's tx.
	Height    int64
	BlockHash [32]byte
	// TxSeenRows is how many chain_tx_seen rows the filed tx has. More than
	// one means it was first saved more than once.
	TxSeenRows int
	// OutputTxSeen is when the tx holding the spent output was first seen,
	// for a P2SH spend; zero if that tx has no seen row.
	OutputTxSeen time.Time
}

func (f AuditFinding) isSpend() bool {
	return f.Row.Source == saver.AddressRowSpentOutput || f.Row.Source == saver.AddressRowSpender
}

// Cause says which saver should have written the row, from the order the
// two txs were seen in.
func (f AuditFinding) Cause() string {
	switch {
	case !f.isSpend():
		return "the tx's own address save did not write it"
	case f.OutputTxSeen.IsZero():
		return "the spent output's tx has no seen row"
	case f.Row.Seen.Before(f.OutputTxSeen):
		return "spend seen before its output: the output's address save should have written it (parent side)"
	case f.Row.Seen.After(f.OutputTxSeen):
		return "output seen before its spend: the spend's own address save should have written it (child side)"
	}
	return "spend and output seen at the same time: either address save should have written it"
}

func (f AuditFinding) String() string {
	s := fmt.Sprintf("missing %s row: addr %s tx %s seen %s (seen rows: %d), found auditing block %d %s",
		f.Row.Source, f.Row.Addr, chainhash.Hash(f.Row.TxHash), f.Row.Seen.UTC().Format(time.RFC3339Nano),
		f.TxSeenRows, f.Height, chainhash.Hash(f.BlockHash))
	if f.Row.Source != saver.AddressRowP2pkhInput {
		s += fmt.Sprintf(", outpoint %s", f.Row.OutPoint.String())
	}
	if f.isSpend() && !f.OutputTxSeen.IsZero() {
		s += fmt.Sprintf(", output tx seen %s", f.OutputTxSeen.UTC().Format(time.RFC3339Nano))
	}
	return s + "; " + f.Cause()
}

func NewAuditAddr(ctx context.Context) *AuditAddr {
	return &AuditAddr{Context: ctx, reported: make(map[addrTxKey]bool), recent: make(map[addrTxKey]bool)}
}

const auditAddrCheckpointInterval = 100

// statusName is the checkpoint a resumed run uses. Each coverage has its
// own: a height audited for P2SH rows only has not been audited for P2PKH
// rows, and the other way round a P2SH-only run must not skip heights
// because a full run got there first on another schedule.
func (a *AuditAddr) statusName() string {
	if a.IncludeP2pkh {
		return item.ProcessStatusAuditAddrP2pkh
	}
	return item.ProcessStatusAuditAddr
}

// Audit checks the blocks from height start to height end, inclusive. A
// negative end, or one past the tip, means the tip: heights that have no
// block yet are never audited or checkpointed. A negative start resumes
// after the last height a resumed run of the same coverage completed (from
// 0 the first time) and, unless DryRun, moves that checkpoint forward; a run
// with an explicit start leaves it alone.
func (a *AuditAddr) Audit(start, end int64) error {
	if a.Now.IsZero() {
		a.Now = time.Now()
	}
	resume := start < 0
	if resume {
		start = 0
		status, err := item.GetProcessStatus(a.Context, 0, a.statusName())
		if err != nil && !client.IsMessageNotSetError(err) {
			return fmt.Errorf("error getting audit addr checkpoint; %w", err)
		} else if status != nil && len(status.Status) == 8 {
			start = jutil.GetInt64Big(status.Status) + 1
		}
	}
	tip, err := chain.GetRecentHeightBlock(a.Context)
	if err != nil {
		return fmt.Errorf("error getting recent height block for audit addr; %w", err)
	}
	if tip == nil {
		return nil
	}
	if end < 0 || end > tip.Height {
		end = tip.Height
	}
	// The checkpoint follows the heights audited in full. It stops before
	// the first height that was not: one with rows too recent to judge, a tx
	// that could not be audited, or no block.
	var checkpoint = start - 1
	var frozen bool
	saveCheckpoint := func() error {
		if !resume || a.DryRun || checkpoint < start {
			return nil
		}
		status := item.NewProcessStatus(0, a.statusName())
		status.Status = jutil.GetInt64DataBig(checkpoint)
		return status.Save()
	}
	lastLog := time.Now()
	for height := start; height <= end; height++ {
		if err := a.Context.Err(); err != nil {
			return err
		}
		heightBlocks, err := chain.GetHeightBlock(a.Context, height)
		if err != nil && !client.IsEntryNotFoundError(err) {
			return fmt.Errorf("error getting height blocks for audit addr height: %d; %w", height, err)
		}
		if len(heightBlocks) == 0 && height > 0 {
			// Every height up to the tip should have a block. One that does
			// not has not been audited, so the checkpoint stays before it.
			a.Gaps++
			frozen = true
			log.Printf("ADDR AUDIT: no block recorded at height %d (tip %d), not audited\n", height, end)
		}
		var held int
		for _, heightBlock := range heightBlocks {
			blockHeld, err := a.auditBlock(heightBlock)
			if err != nil {
				return fmt.Errorf("error auditing block %d %s; %w", height, chainhash.Hash(heightBlock.BlockHash), err)
			}
			held += blockHeld
		}
		if held > 0 {
			frozen = true
		}
		if !frozen {
			checkpoint = height
			if height%auditAddrCheckpointInterval == 0 {
				if err := saveCheckpoint(); err != nil {
					return fmt.Errorf("error saving audit addr checkpoint; %w", err)
				}
			}
		}
		if time.Since(lastLog) > 10*time.Second {
			lastLog = time.Now()
			log.Printf("Auditing addr: height %d of %d, %s\n", height, end, a.Summary())
		}
	}
	if err := saveCheckpoint(); err != nil {
		return fmt.Errorf("error saving audit addr checkpoint; %w", err)
	}
	return nil
}

func (a *AuditAddr) Summary() string {
	return fmt.Sprintf("%d blocks, %d txs, %d rows checked, %d findings, %d fixed, %d too recent, "+
		"%d under another seen time, %d txs without a seen row, %d txs with incomplete chain rows, "+
		"%d blocks with an incomplete tx list, %d heights without a block",
		a.Blocks, a.Txs, a.Rows, len(a.Findings), a.Fixed, a.Recent, a.Redated, a.Unseen, a.Incomplete,
		a.IncompleteBlocks, a.Gaps)
}

// auditBlock audits a block's txs a page at a time and returns how many
// things in it could not be audited yet (rows too recent to judge, txs with
// incomplete chain rows or no seen row): more than none holds the checkpoint
// before the block.
func (a *AuditAddr) auditBlock(heightBlock *chain.HeightBlock) (int, error) {
	var held int
	var startIndex uint32
	var done = make(map[[32]byte]bool)
	var indexes = make(map[uint32]bool)
	var hashIndex = make(map[[32]byte]uint32)
	var repeated bool
	for {
		blockTxs, err := chain.GetBlockTxs(chain.BlockTxsRequest{
			Context:    a.Context,
			BlockHash:  heightBlock.BlockHash,
			StartIndex: startIndex,
			Limit:      client.LargeLimit,
		})
		if err != nil {
			return 0, fmt.Errorf("error getting block txs; %w", err)
		}
		var txHashes [][32]byte
		for _, blockTx := range blockTxs {
			indexes[blockTx.Index] = true
			// The same entry can come back at a page boundary. The same tx
			// under two indexes cannot be right: one of them should be
			// another tx, which is then not in the list.
			if index, ok := hashIndex[blockTx.TxHash]; ok && index != blockTx.Index {
				repeated = true
			}
			hashIndex[blockTx.TxHash] = blockTx.Index
			if blockTx.Index > startIndex {
				startIndex = blockTx.Index
			}
			// A page starts at the last index of the one before.
			if !done[blockTx.TxHash] {
				done[blockTx.TxHash] = true
				txHashes = append(txHashes, blockTx.TxHash)
			}
		}
		if len(txHashes) > 0 {
			txs, incomplete, err := getAuditTxs(a.Context, txHashes)
			if err != nil {
				return 0, err
			}
			for _, txHash := range incomplete {
				a.Incomplete++
				held++
				log.Printf("ADDR AUDIT: confirmed tx with missing or inconsistent chain rows, not audited: %s (block %d %s)\n",
					chainhash.Hash(txHash), heightBlock.Height, chainhash.Hash(heightBlock.BlockHash))
			}
			pageHeld, err := a.auditTxs(txs, heightBlock)
			if err != nil {
				return 0, err
			}
			held += pageHeld
		}
		if len(blockTxs) < client.LargeLimit {
			break
		}
	}
	a.Blocks++
	// The txs audited are the block's only if its list of txs is whole: an
	// entry for every index from 0, as many as the block is recorded to
	// have, and each a different tx. A tx missing from the list was never
	// looked at.
	problem, err := a.blockTxsProblem(heightBlock, indexes)
	if err != nil {
		return 0, err
	}
	if problem == "" && repeated {
		problem = "a tx is listed under more than one index"
	}
	if problem != "" {
		a.IncompleteBlocks++
		held++
		log.Printf("ADDR AUDIT: block's list of txs is incomplete, not fully audited: %s (block %d %s)\n",
			problem, heightBlock.Height, chainhash.Hash(heightBlock.BlockHash))
	}
	return held, nil
}

// blockTxsProblem says what is wrong with the set of tx indexes read for a
// block, or nothing.
func (a *AuditAddr) blockTxsProblem(heightBlock *chain.HeightBlock, indexes map[uint32]bool) (string, error) {
	if len(indexes) == 0 {
		return "no txs", nil
	}
	for index := uint32(0); index < uint32(len(indexes)); index++ {
		if !indexes[index] {
			return fmt.Sprintf("tx index %d missing of %d read", index, len(indexes)), nil
		}
	}
	blockInfo, err := chain.GetBlockInfo(a.Context, heightBlock.BlockHash)
	if err != nil && !client.IsEntryNotFoundError(err) && !client.IsMessageNotSetError(err) {
		return "", fmt.Errorf("error getting block info for audit addr; %w", err)
	}
	// Without a recorded count, missing last txs cannot be seen.
	if blockInfo != nil && blockInfo.TxCount > 0 && blockInfo.TxCount != len(indexes) {
		return fmt.Sprintf("%d txs read, block has %d", len(indexes), blockInfo.TxCount), nil
	}
	return "", nil
}

// getAuditTxs reads the given txs back whole and returns the ones that are
// complete; the hashes of the rest are returned separately. An incomplete
// tx cannot be audited: the rows the saver writes for it cannot be worked
// out from part of it. See chain.GetVerifiedTxs.
func getAuditTxs(ctx context.Context, txHashes [][32]byte) ([]dbi.Tx, [][32]byte, error) {
	verified, incomplete, err := chain.GetVerifiedTxs(ctx, txHashes)
	if err != nil {
		return nil, nil, fmt.Errorf("error getting txs for audit addr; %w", err)
	}
	var txs = make([]dbi.Tx, 0, len(verified))
	for _, txHash := range txHashes {
		if msgTx, ok := verified[txHash]; ok {
			txs = append(txs, dbi.Tx{Hash: txHash, MsgTx: msgTx})
		}
	}
	return txs, incomplete, nil
}

func seenTxKey(seenTx *addr.SeenTx) string {
	return string(seenTx.GetUid())
}

// auditTxs checks the rows the saver writes for a set of txs.
func (a *AuditAddr) auditTxs(txs []dbi.Tx, heightBlock *chain.HeightBlock) (int, error) {
	var txHashes = make([][32]byte, len(txs))
	for i := range txs {
		txHashes[i] = txs[i].Hash
	}
	var seenRows = make(map[[32]byte][]time.Time)
	addSeens := func(hashes [][32]byte) error {
		if len(hashes) == 0 {
			return nil
		}
		txSeens, err := chain.GetTxSeens(a.Context, hashes)
		if err != nil && !client.IsEntryNotFoundError(err) {
			return fmt.Errorf("error getting tx seens for audit addr; %w", err)
		}
		for _, hash := range hashes {
			seenRows[hash] = nil
		}
		for _, txSeen := range txSeens {
			seenRows[txSeen.TxHash] = append(seenRows[txSeen.TxHash], txSeen.Timestamp)
		}
		return nil
	}
	earliest := func(hash [32]byte) time.Time {
		var first time.Time
		for _, seen := range seenRows[hash] {
			if first.IsZero() || seen.Before(first) {
				first = seen
			}
		}
		return first
	}
	if err := addSeens(txHashes); err != nil {
		return 0, err
	}
	var held int
	var block = new(dbi.Block)
	for _, tx := range txs {
		if len(seenRows[tx.Hash]) == 0 {
			a.Unseen++
			held++
			log.Printf("ADDR AUDIT: confirmed tx with no seen row, not audited: %s (block %d %s)\n",
				chainhash.Hash(tx.Hash), heightBlock.Height, chainhash.Hash(heightBlock.BlockHash))
			continue
		}
		tx.Seen = earliest(tx.Hash)
		block.Transactions = append(block.Transactions, tx)
	}
	a.Txs += int64(len(block.Transactions))
	if len(block.Transactions) == 0 {
		return held, nil
	}
	addressSaver := saver.NewAddress(false)
	addressSaver.SkipP2pkh = !a.IncludeP2pkh
	rows, err := addressSaver.Rows(a.Context, block)
	if err != nil {
		return 0, fmt.Errorf("error getting saver rows for audit addr; %w", err)
	}
	a.Rows += int64(len(rows))
	exists := func(seenTxs []*addr.SeenTx) (map[string]bool, error) {
		existing, err := addr.GetExistingSeenTxs(a.Context, seenTxs)
		if err != nil {
			return nil, fmt.Errorf("error checking rows for audit addr; %w", err)
		}
		var found = make(map[string]bool, len(existing))
		for _, seenTx := range existing {
			found[seenTxKey(seenTx)] = true
		}
		return found, nil
	}
	var expected = make([]*addr.SeenTx, len(rows))
	for i := range rows {
		expected[i] = &rows[i].SeenTx
	}
	found, err := exists(expected)
	if err != nil {
		return 0, err
	}
	var missing []saver.AddressRow
	var needSeens [][32]byte
	for _, row := range rows {
		if found[seenTxKey(&row.SeenTx)] {
			continue
		}
		missing = append(missing, row)
		if _, ok := seenRows[row.TxHash]; !ok {
			needSeens = append(needSeens, row.TxHash)
		}
		if row.Source == saver.AddressRowSpentOutput || row.Source == saver.AddressRowSpender {
			if _, ok := seenRows[row.OutPoint.Hash]; !ok {
				needSeens = append(needSeens, row.OutPoint.Hash)
			}
		}
	}
	if len(missing) == 0 {
		return held, nil
	}
	if err := addSeens(needSeens); err != nil {
		return 0, err
	}
	// A row dated by another of its tx's seen times is there, just keyed by
	// that time.
	var redated []*addr.SeenTx
	for _, row := range missing {
		for _, seen := range seenRows[row.TxHash] {
			if !seen.Equal(row.Seen) {
				redated = append(redated, &addr.SeenTx{Addr: row.Addr, Seen: seen, TxHash: row.TxHash})
			}
		}
	}
	foundRedated, err := exists(redated)
	if err != nil {
		return 0, err
	}
	var hasRedated = make(map[addrTxKey]bool)
	for _, seenTx := range redated {
		if foundRedated[seenTxKey(seenTx)] {
			hasRedated[getAddrTxKey(seenTx.Addr, seenTx.TxHash)] = true
		}
	}
	var toSave []db.Object
	for _, row := range missing {
		if hasRedated[getAddrTxKey(row.Addr, row.TxHash)] {
			a.Redated++
			continue
		}
		if a.Now.Sub(row.Seen) < a.Grace {
			if key := getAddrTxKey(row.Addr, row.TxHash); !a.recent[key] {
				a.recent[key] = true
				a.Recent++
			}
			held++
			continue
		}
		if a.reported[getAddrTxKey(row.Addr, row.TxHash)] {
			continue
		}
		a.reported[getAddrTxKey(row.Addr, row.TxHash)] = true
		finding := AuditFinding{
			Row:        row,
			Height:     heightBlock.Height,
			BlockHash:  heightBlock.BlockHash,
			TxSeenRows: len(seenRows[row.TxHash]),
		}
		if finding.isSpend() {
			finding.OutputTxSeen = earliest(row.OutPoint.Hash)
		}
		a.Findings = append(a.Findings, finding)
		log.Printf("ADDR AUDIT FINDING: %s\n", finding)
		seenTx := row.SeenTx
		toSave = append(toSave, &seenTx)
	}
	if !a.DryRun && len(toSave) > 0 {
		if err := db.Save(toSave); err != nil {
			return 0, fmt.Errorf("error saving missing rows for audit addr; %w", err)
		}
		a.Fixed += int64(len(toSave))
	}
	return held, nil
}
