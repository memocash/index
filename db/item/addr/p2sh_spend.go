package addr

import (
	"context"
	"fmt"
	"time"

	"github.com/jchavannes/btcd/wire"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/db/item/db"
	"github.com/memocash/index/ref/bitcoin/memo"
	"github.com/memocash/index/ref/bitcoin/wallet"
)

// A P2SH spend is filed under the address of the output it spends. The
// unlock script cannot say which that is (a P2SH20 spend and a P2SH32 spend
// of one redeem script are identical), so it takes a lookup, and because
// txs are saved in parallel the spent output may not be saved yet when the
// spend is. The two lookups here are the two sides that together cover
// every order of arrival; the live saver and the backfills share them so
// they write the same rows.
//
//	child side:  a spend looks up the outputs it spends (GetSpentOutputAddrs)
//	parent side: an output looks up the txs spending it (GetP2shSpends)

// P2shSpend is an input spending a P2SH output: input Index of tx TxHash
// spends OutPoint, which is locked to Addr. Seen is the spender's earliest
// seen time.
type P2shSpend struct {
	Addr     wallet.LockAddr
	OutPoint wire.OutPoint
	TxHash   [32]byte
	Index    uint32
	Seen     time.Time
}

// SeenTx is the address history row for the spend.
func (s P2shSpend) SeenTx() *SeenTx {
	return &SeenTx{Addr: s.Addr, Seen: s.Seen, TxHash: s.TxHash}
}

// GetSpentOutputAddrs is the child side: it returns the address of each
// given outpoint whose output is saved. An outpoint missing from the result
// is not saved (yet); one present with a zero address is saved but its lock
// script is no supported address. Callers filing P2SH spends keep only the
// addresses that are IsP2SH.
func GetSpentOutputAddrs(ctx context.Context, outPoints []wire.OutPoint) (map[wire.OutPoint]wallet.LockAddr, error) {
	if len(outPoints) == 0 {
		return nil, nil
	}
	txOutputs, err := chain.GetTxOutputs(ctx, outPointsToOuts(outPoints))
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, fmt.Errorf("error getting spent outputs for p2sh spends; %w", err)
	}
	return outputAddrs(txOutputs), nil
}

func outputAddrs(txOutputs []*chain.TxOutput) map[wire.OutPoint]wallet.LockAddr {
	var addrs = make(map[wire.OutPoint]wallet.LockAddr, len(txOutputs))
	for _, txOutput := range txOutputs {
		// An unsupported lock script leaves the zero address.
		address, _ := wallet.GetLockAddrFromLockScript(txOutput.LockScript)
		addrs[wire.OutPoint{Hash: txOutput.TxHash, Index: txOutput.Index}] = address
	}
	return addrs
}

// GetP2shSpends is the parent side: for the given P2SH outputs and their
// addresses it returns the saved spends, dated by each spender's earliest
// seen time. An outpoint can have several spenders (double spends); each is
// returned.
//
// A spender with no chain_tx_seen row is skipped, not an error. Its
// chain_output_input row and its chain_tx_seen row live on different shards
// and are not written atomically, so that state means the spender's own
// save is still in flight: its address rows have not been written yet, and
// when they are, its child side lookup will find this output. Failing or
// guessing a time here would break that.
func GetP2shSpends(ctx context.Context, outputs map[wire.OutPoint]wallet.LockAddr) ([]P2shSpend, error) {
	if len(outputs) == 0 {
		return nil, nil
	}
	var outPoints = make([]wire.OutPoint, 0, len(outputs))
	for outPoint := range outputs {
		outPoints = append(outPoints, outPoint)
	}
	outputInputs, err := chain.GetOutputInputs(ctx, outPointsToOuts(outPoints))
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, fmt.Errorf("error getting spenders of p2sh outputs; %w", err)
	}
	if len(outputInputs) == 0 {
		return nil, nil
	}
	var spenders = make([][32]byte, 0, len(outputInputs))
	var seenSpender = make(map[[32]byte]struct{}, len(outputInputs))
	for _, outputInput := range outputInputs {
		if _, ok := seenSpender[outputInput.Hash]; !ok {
			seenSpender[outputInput.Hash] = struct{}{}
			spenders = append(spenders, outputInput.Hash)
		}
	}
	txSeens, err := chain.GetTxSeens(ctx, spenders)
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, fmt.Errorf("error getting seen times of p2sh spenders; %w", err)
	}
	return p2shSpends(outputs, outputInputs, txSeens), nil
}

func p2shSpends(outputs map[wire.OutPoint]wallet.LockAddr, outputInputs []*chain.OutputInput, txSeens []*chain.TxSeen) []P2shSpend {
	seenTimes := EarliestSeens(txSeens)
	var spends []P2shSpend
	for _, outputInput := range outputInputs {
		outPoint := wire.OutPoint{Hash: outputInput.PrevHash, Index: outputInput.PrevIndex}
		address, ok := outputs[outPoint]
		if !ok || !address.IsP2SH() {
			continue
		}
		seen, ok := seenTimes[outputInput.Hash]
		if !ok {
			// Spender still being saved; it will file itself. See above.
			continue
		}
		spends = append(spends, P2shSpend{
			Addr:     address,
			OutPoint: outPoint,
			TxHash:   outputInput.Hash,
			Index:    outputInput.Index,
			Seen:     seen,
		})
	}
	return spends
}

// EarliestSeens returns each tx's earliest seen time. A tx can have more
// than one chain_tx_seen row (two concurrent first saves); every writer of
// address rows uses the earliest so they all produce the same key.
func EarliestSeens(txSeens []*chain.TxSeen) map[[32]byte]time.Time {
	var seenTimes = make(map[[32]byte]time.Time, len(txSeens))
	for _, txSeen := range txSeens {
		if existing, ok := seenTimes[txSeen.TxHash]; !ok || txSeen.Timestamp.Before(existing) {
			seenTimes[txSeen.TxHash] = txSeen.Timestamp
		}
	}
	return seenTimes
}

// GetExistingSeenTxs returns those of the given rows that are saved.
func GetExistingSeenTxs(ctx context.Context, seenTxs []*SeenTx) ([]*SeenTx, error) {
	if len(seenTxs) == 0 {
		return nil, nil
	}
	var shardUids = make(map[uint32][][]byte)
	for _, seenTx := range seenTxs {
		shard := db.GetShardIdFromByte32(seenTx.Addr.Bytes())
		shardUids[shard] = append(shardUids[shard], seenTx.GetUid())
	}
	messages, err := db.GetSpecific(ctx, db.TopicAddrSeenTx, shardUids)
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, fmt.Errorf("error getting specific addr seen txs; %w", err)
	}
	var existing = make([]*SeenTx, 0, len(messages))
	for i := range messages {
		var seenTx = new(SeenTx)
		db.Set(seenTx, messages[i])
		if seenTx.Addr.IsZero() {
			continue
		}
		existing = append(existing, seenTx)
	}
	return existing, nil
}

func outPointsToOuts(outPoints []wire.OutPoint) []memo.Out {
	var outs = make([]memo.Out, len(outPoints))
	for i := range outPoints {
		outs[i] = memo.Out{TxHash: append([]byte{}, outPoints[i].Hash[:]...), Index: outPoints[i].Index}
	}
	return outs
}
