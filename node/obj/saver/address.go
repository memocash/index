package saver

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jchavannes/btcd/chaincfg/chainhash"
	"github.com/jchavannes/btcd/wire"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/db/item/db"
	"github.com/memocash/index/ref/bitcoin/memo"
	"github.com/memocash/index/ref/bitcoin/wallet"
	"github.com/memocash/index/ref/dbi"
)

// Address writes the addr_seen_tx rows for every address a tx pays to or
// spends from, so each address key holds exactly that address's outputs and
// spends.
//
// Outputs resolve from the lock script (P2PKH, P2SH20 or P2SH32). A P2PKH
// input resolves from the pubkey in its unlock script, with no lookup,
// unless the unlock script could also be a P2SH spend (see
// wallet.UnlockAmbiguous); then the output spent decides, and the pubkey
// address is used only when that output is not P2SH or is not saved yet. A
// P2SH input cannot be resolved from its unlock script: a P2SH20 spend and a P2SH32 spend of one redeem
// script have identical unlock scripts, and only the spent output says
// which it is. So a P2SH spend is filed under the address of the output it
// spends, found by lookup. Txs are saved in parallel, so that output may
// not be saved yet; two lookups cover every order of arrival:
//
//   - child side: each P2SH-shaped input looks up the output it spends and,
//     if that is saved and P2SH, files the tx under the output's address;
//   - parent side: each P2SH output looks up the txs already spending it
//     and files each of them under its address.
//
// This is complete because the tx saver (TxMinimal) finishes writing a tx's
// chain rows, on every shard, before this saver runs for that tx. If a
// spend's child side misses the output, the output's tx had not finished
// TxMinimal, while the spend's own had; the output's parent side therefore
// runs later and finds the spend. If both see each other they write the
// same key twice, which is harmless. Nothing is ever filed under the hash
// of a redeem script taken from an unlock script.
//
// INVARIANT: TxMinimal must run before Address (see NewCombinedTx).
type Address struct {
	Verbose     bool
	P2shCount   int64
	P2sh32Count int64
	P2pkhCount  int64
	SkipP2pkh   bool
	// P2shSpendResolved counts P2SH-shaped inputs filed from their spent
	// output (child side).
	P2shSpendResolved int64
	// P2shSpendDeferred counts P2SH-shaped inputs whose spent output was not
	// saved; the output's saver files them when it arrives.
	P2shSpendDeferred int64
	// P2shSpenderWritten counts rows written for txs spending this chunk's
	// P2SH outputs (parent side) that the chunk did not already write.
	P2shSpenderWritten int64
	// P2shKeyRowsRemoved counts provisional P2PKH rows taken back from
	// spends that turned out to be P2SH (see staleKeyRows).
	P2shKeyRowsRemoved int64
}

type addrTx struct {
	Addr   wallet.LockAddr
	TxHash [32]byte
}

// AddressRowSource says why a tx is filed under an address.
type AddressRowSource int

const (
	// AddressRowOutput: the tx pays to the address.
	AddressRowOutput AddressRowSource = iota
	// AddressRowP2pkhInput: the tx spends from the address, known from the
	// pubkey in the unlock script.
	AddressRowP2pkhInput
	// AddressRowSpentOutput: the tx spends a P2SH output locked to the
	// address, found by the tx looking up the output (child side).
	AddressRowSpentOutput
	// AddressRowSpender: the tx spends a P2SH output locked to the address,
	// found by the output's tx looking up its spenders (parent side).
	AddressRowSpender
)

func (s AddressRowSource) String() string {
	switch s {
	case AddressRowOutput:
		return "output"
	case AddressRowP2pkhInput:
		return "p2pkh-input"
	case AddressRowSpentOutput:
		return "p2sh-spend-found-by-spender"
	case AddressRowSpender:
		return "p2sh-spend-found-by-output"
	}
	return "unknown"
}

// AddressRow is one addr_seen_tx row the saver writes, with the reason for
// it. OutPoint is the output paid (AddressRowOutput) or the output spent
// (the two P2SH spend sources); it is unset for a P2PKH input. A tx touching
// an address in several ways has one row, with the first reason found.
type AddressRow struct {
	addr.SeenTx
	Source   AddressRowSource
	OutPoint wire.OutPoint
	// InputIndex is the spending input, for AddressRowSpender.
	InputIndex uint32
}

// AddressPlan is what the saver has worked out for a chunk of txs: the rows
// to write, and what it needs to reconcile once they are written.
type AddressPlan struct {
	Rows []AddressRow
	// spends are the saved spends of the chunk's P2SH outputs (parent side),
	// including spenders that are in the chunk themselves.
	spends []addr.P2shSpend
	// resolved are inputs that could have been P2PKH spends and were found
	// to spend a P2SH output: the tx may have been filed under the key's
	// address by an earlier save, before that output was known.
	resolved []addrTx
	// provisional are inputs that could be either, whose output was not
	// saved: the tx is filed under the key's address for now.
	provisional []provisionalInput
}

type provisionalInput struct {
	TxHash   [32]byte
	Seen     time.Time
	PrevOut  wire.OutPoint
	Fallback wallet.LockAddr
}

func (a *Address) SaveTxs(ctx context.Context, b *dbi.Block) error {
	plan, err := a.Plan(ctx, b)
	if err != nil {
		return err
	}
	return a.SavePlan(ctx, plan)
}

// Rows works out the rows SaveTxs writes for a chunk of txs, without
// writing them. The address audit uses it to check an index against exactly
// the saver's rule.
func (a *Address) Rows(ctx context.Context, b *dbi.Block) ([]AddressRow, error) {
	plan, err := a.Plan(ctx, b)
	if err != nil {
		return nil, err
	}
	return plan.Rows, nil
}

// SavePlan writes a plan's rows and then reconciles inputs that could be
// P2PKH or P2SH spends (wallet.UnlockAmbiguous). Such an input is filed
// under its key's P2PKH address while the output it spends is not saved,
// because it almost always is a P2PKH spend and nothing would file it
// later. If the output is P2SH, that row is under an address the tx has
// nothing to do with, and an address's history would depend on the order
// two txs were saved in. So, after the rows are written:
//
//   - each provisional input's output is looked up once more. The spend's
//     save and the output's save can overlap: this second look, after the
//     provisional row is written, and the output's own check below, after
//     its chain rows are written, cannot both miss each other.
//   - the provisional rows of spends now known to be P2SH are taken back:
//     those this chunk resolved itself, on either look, and those the
//     chunk's P2SH outputs claim (see staleKeyRows).
//
// A subscriber to the key's address has by then been sent the tx; taking
// the row back sends nothing.
func (a *Address) SavePlan(ctx context.Context, plan *AddressPlan) error {
	var objects = make([]db.Object, len(plan.Rows))
	for i := range plan.Rows {
		objects[i] = &plan.Rows[i].SeenTx
	}
	if err := db.Save(objects); err != nil {
		return fmt.Errorf("error saving db tx objects; %w", err)
	}
	var candidates = make(map[addrTx]bool)
	for _, key := range plan.resolved {
		candidates[key] = true
	}
	if len(plan.provisional) > 0 {
		var prevOuts = make([]wire.OutPoint, len(plan.provisional))
		for i := range plan.provisional {
			prevOuts[i] = plan.provisional[i].PrevOut
		}
		spentAddrs, err := addr.GetSpentOutputAddrs(ctx, prevOuts)
		if err != nil {
			return fmt.Errorf("error rechecking spent outputs of provisional p2pkh rows; %w", err)
		}
		var late []db.Object
		for _, input := range plan.provisional {
			address, found := spentAddrs[input.PrevOut]
			if !found || !address.IsP2SH() {
				continue
			}
			a.P2shSpendResolved++
			late = append(late, &addr.SeenTx{Addr: address, Seen: input.Seen, TxHash: input.TxHash})
			candidates[addrTx{input.Fallback, input.TxHash}] = true
		}
		if err := db.Save(late); err != nil {
			return fmt.Errorf("error saving late resolved p2sh spends; %w", err)
		}
	}
	stale, err := a.staleKeyRows(ctx, candidates, plan.spends)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		a.P2shKeyRowsRemoved += int64(len(stale))
		if err := db.Remove(stale); err != nil {
			return fmt.Errorf("error removing provisional p2pkh rows of p2sh spends; %w", err)
		}
	}
	return nil
}

// staleKeyRows returns the provisional P2PKH rows to take back: rows under
// a key's address for a tx whose input with that key spends a P2SH output.
// candidates are the (key address, tx) pairs already known to be that;
// spends are P2SH spends found from their outputs, whose inputs are checked
// here for being ambiguous.
//
// A row is only removed on proof that the tx has no other claim on the
// address. The tx is read back whole and verified against its hash
// (chain.GetVerifiedTxs); a tx that cannot be is left alone, since a missing
// row could be the claim. Then no output of it may pay the address, and
// every input of it with that key must spend a saved P2SH output: one whose
// output is not saved, or is not P2SH, keeps the row.
func (a *Address) staleKeyRows(ctx context.Context, candidates map[addrTx]bool, spends []addr.P2shSpend) ([]db.Object, error) {
	if len(candidates) == 0 && len(spends) == 0 {
		return nil, nil
	}
	var txHashes [][32]byte
	var hasTx = make(map[[32]byte]bool)
	addTx := func(txHash [32]byte) {
		if !hasTx[txHash] {
			hasTx[txHash] = true
			txHashes = append(txHashes, txHash)
		}
	}
	for key := range candidates {
		addTx(key.TxHash)
	}
	for _, spend := range spends {
		addTx(spend.TxHash)
	}
	verified, _, err := chain.GetVerifiedTxs(ctx, txHashes)
	if err != nil {
		return nil, fmt.Errorf("error getting spenders for provisional p2pkh rows; %w", err)
	}
	for _, spend := range spends {
		msgTx, ok := verified[spend.TxHash]
		if !ok || int(spend.Index) >= len(msgTx.TxIn) {
			continue
		}
		if kind, p2pkhAddr := wallet.ClassifyUnlockScript(msgTx.TxIn[spend.Index].SignatureScript); kind == wallet.UnlockAmbiguous {
			candidates[addrTx{p2pkhAddr.LockAddr(), spend.TxHash}] = true
		}
	}
	var prevOuts []wire.OutPoint
	var prevOutKeys = make(map[wire.OutPoint][]addrTx)
	for key := range candidates {
		msgTx, ok := verified[key.TxHash]
		if !ok {
			// Not read back whole: unknown, so the row stays.
			delete(candidates, key)
			continue
		}
		for _, txOut := range msgTx.TxOut {
			if address, err := wallet.GetLockAddrFromLockScript(txOut.PkScript); err == nil && address == key.Addr {
				delete(candidates, key)
			}
		}
		for _, txIn := range msgTx.TxIn {
			kind, p2pkhAddr := wallet.ClassifyUnlockScript(txIn.SignatureScript)
			if (kind != wallet.UnlockP2pkh && kind != wallet.UnlockAmbiguous) || p2pkhAddr.LockAddr() != key.Addr {
				continue
			}
			if kind == wallet.UnlockP2pkh {
				delete(candidates, key)
				continue
			}
			prevOuts = append(prevOuts, txIn.PreviousOutPoint)
			prevOutKeys[txIn.PreviousOutPoint] = append(prevOutKeys[txIn.PreviousOutPoint], key)
		}
	}
	spentAddrs, err := addr.GetSpentOutputAddrs(ctx, prevOuts)
	if err != nil {
		return nil, fmt.Errorf("error getting spent outputs for provisional p2pkh rows; %w", err)
	}
	for prevOut, keys := range prevOutKeys {
		if address, found := spentAddrs[prevOut]; !found || !address.IsP2SH() {
			for _, key := range keys {
				delete(candidates, key)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// The row may be under any of the tx's seen times.
	var candidateTxs [][32]byte
	for key := range candidates {
		candidateTxs = append(candidateTxs, key.TxHash)
	}
	txSeens, err := chain.GetTxSeens(ctx, candidateTxs)
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, fmt.Errorf("error getting seen times for provisional p2pkh rows; %w", err)
	}
	var possible []*addr.SeenTx
	for _, txSeen := range txSeens {
		for key := range candidates {
			if key.TxHash == txSeen.TxHash {
				possible = append(possible, &addr.SeenTx{Addr: key.Addr, Seen: txSeen.Timestamp, TxHash: key.TxHash})
			}
		}
	}
	existing, err := addr.GetExistingSeenTxs(ctx, possible)
	if err != nil {
		return nil, fmt.Errorf("error checking provisional p2pkh rows; %w", err)
	}
	var stale = make([]db.Object, len(existing))
	for i := range existing {
		stale[i] = existing[i]
	}
	return stale, nil
}

// Plan works out what SaveTxs writes for a chunk of txs, without writing
// anything.
func (a *Address) Plan(ctx context.Context, b *dbi.Block) (*AddressPlan, error) {
	if b.IsNil() {
		return nil, fmt.Errorf("error nil block")
	}
	var plan = new(AddressPlan)
	// The addresses each tx is filed under; one row per address per tx.
	var txAddrs = make([]map[wallet.LockAddr]AddressRow, len(b.Transactions))
	file := func(i int, address wallet.LockAddr, source AddressRowSource, outPoint wire.OutPoint) {
		if _, ok := txAddrs[i][address]; ok {
			return
		}
		txAddrs[i][address] = AddressRow{
			SeenTx:   addr.SeenTx{Addr: address, Seen: b.Transactions[i].Seen, TxHash: b.Transactions[i].Hash},
			Source:   source,
			OutPoint: outPoint,
		}
	}
	// Prevouts of this chunk's inputs that may be P2SH spends, and the txs
	// spending them; fallback is the pubkey address of an input that may be
	// a P2PKH spend instead.
	type prevOutSpender struct {
		tx       int
		fallback wallet.LockAddr
	}
	var p2shPrevOuts []wire.OutPoint
	var p2shPrevOutTxs = make(map[wire.OutPoint][]prevOutSpender)
	// This chunk's P2SH outputs.
	var p2shOutputs = make(map[wire.OutPoint]wallet.LockAddr)
	for i, transaction := range b.Transactions {
		var tx = transaction.MsgTx
		txAddrs[i] = make(map[wallet.LockAddr]AddressRow)
		for j := range tx.TxIn {
			if memo.IsCoinbaseInput(tx.TxIn[j]) {
				continue
			}
			var spender = prevOutSpender{tx: i}
			switch kind, p2pkhAddr := wallet.ClassifyUnlockScript(tx.TxIn[j].SignatureScript); kind {
			case wallet.UnlockP2pkh:
				file(i, p2pkhAddr.LockAddr(), AddressRowP2pkhInput, wire.OutPoint{})
				continue
			case wallet.UnlockAmbiguous:
				spender.fallback = p2pkhAddr.LockAddr()
			case wallet.UnlockP2sh:
			default:
				continue
			}
			prevOut := tx.TxIn[j].PreviousOutPoint
			if _, ok := p2shPrevOutTxs[prevOut]; !ok {
				p2shPrevOuts = append(p2shPrevOuts, prevOut)
			}
			p2shPrevOutTxs[prevOut] = append(p2shPrevOutTxs[prevOut], spender)
		}
		for h := range tx.TxOut {
			address, err := wallet.GetLockAddrFromLockScript(tx.TxOut[h].PkScript)
			if err != nil {
				continue
			}
			outPoint := wire.OutPoint{Hash: transaction.Hash, Index: uint32(h)}
			file(i, address, AddressRowOutput, outPoint)
			if address.IsP2SH() {
				p2shOutputs[outPoint] = address
			}
		}
	}
	// Child side: file each P2SH-shaped spend under the address of the
	// output it spends, when that output is saved and is P2SH.
	spentAddrs, err := addr.GetSpentOutputAddrs(ctx, p2shPrevOuts)
	if err != nil {
		return nil, fmt.Errorf("error getting spent output addresses for address saver; %w", err)
	}
	for _, prevOut := range p2shPrevOuts {
		address, found := spentAddrs[prevOut]
		for _, spender := range p2shPrevOutTxs[prevOut] {
			switch {
			case found && address.IsP2SH():
				a.P2shSpendResolved++
				file(spender.tx, address, AddressRowSpentOutput, prevOut)
				if !spender.fallback.IsZero() {
					plan.resolved = append(plan.resolved, addrTx{spender.fallback, b.Transactions[spender.tx].Hash})
				}
			case !spender.fallback.IsZero():
				// May be a P2PKH spend, and the output is not P2SH or not
				// saved yet: file it as one, as an unambiguous P2PKH input
				// is. If the output is not saved, the row is provisional:
				// see SavePlan.
				file(spender.tx, spender.fallback, AddressRowP2pkhInput, wire.OutPoint{})
				if !found {
					plan.provisional = append(plan.provisional, provisionalInput{
						TxHash:   b.Transactions[spender.tx].Hash,
						Seen:     b.Transactions[spender.tx].Seen,
						PrevOut:  prevOut,
						Fallback: spender.fallback,
					})
				}
			case !found:
				a.P2shSpendDeferred++
			}
			// Otherwise it only looked like a P2SH spend: nothing to file.
		}
	}
	var rows []AddressRow
	var written = make(map[addrTx]struct{})
	for i, transaction := range b.Transactions {
		txHash := chainhash.Hash(transaction.Hash)
		if a.Verbose {
			log.Printf("tx: %s\n", txHash.String())
		}
		for address, row := range txAddrs[i] {
			switch {
			case address.IsP2SH32():
				a.P2sh32Count++
				if a.Verbose {
					log.Printf("p2sh32: %s (%s)\n", address.String(), txHash.String())
				}
			case address.Addr().IsP2SH():
				a.P2shCount++
				if a.Verbose {
					log.Printf("p2sh: %s (%s)\n", address.String(), txHash.String())
				}
			case address.Addr().IsP2PKH():
				a.P2pkhCount++
				if a.SkipP2pkh {
					continue
				}
			}
			written[addrTx{address, transaction.Hash}] = struct{}{}
			rows = append(rows, row)
		}
	}
	// Parent side: file the txs already spending this chunk's P2SH outputs.
	// INVARIANT: a spender with no seen row is skipped, never an error and
	// never dated by a guess (addr.GetP2shSpends does this). That state
	// means the spender's own save is still in flight, and its child side
	// will find these outputs when it gets here.
	spends, err := addr.GetP2shSpends(ctx, p2shOutputs)
	if err != nil {
		return nil, fmt.Errorf("error getting spends of p2sh outputs for address saver; %w", err)
	}
	plan.spends = spends
	for _, spend := range spends {
		key := addrTx{spend.Addr, spend.TxHash}
		if _, ok := written[key]; ok {
			// The spender is in this chunk and filed itself, or spends
			// several of these outputs.
			continue
		}
		written[key] = struct{}{}
		a.P2shSpenderWritten++
		rows = append(rows, AddressRow{
			SeenTx: *spend.SeenTx(), Source: AddressRowSpender, OutPoint: spend.OutPoint, InputIndex: spend.Index,
		})
	}
	if a.Verbose && len(p2shPrevOuts)+len(p2shOutputs) > 0 {
		log.Printf("address saver p2sh: %d spent outputs looked up, %d p2sh outputs; totals: %d spends resolved, "+
			"%d deferred, %d written for spenders\n", len(p2shPrevOuts), len(p2shOutputs),
			a.P2shSpendResolved, a.P2shSpendDeferred, a.P2shSpenderWritten)
	}
	plan.Rows = rows
	return plan, nil
}

func NewAddress(verbose bool) *Address {
	return &Address{
		Verbose: verbose,
	}
}
