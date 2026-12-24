package chain

import (
	"context"
	"fmt"
	"sort"

	"github.com/jchavannes/btcd/wire"
	"github.com/memocash/index/db/client"
)

// GetVerifiedTxs reads the given txs back from their chain rows, in full,
// and returns those that are complete, by hash; the hashes of the rest are
// returned separately. The reads are not capped (see
// GetTxInputsByHashesUncapped), so a tx of any size is read whole.
//
// A tx is complete when its tx row, inputs and outputs rebuild to its own
// hash. That catches a missing row anywhere, including a missing last input
// or output, which leaves no gap to see. Callers that draw a conclusion from
// what a tx does not contain (an audit passing it, a cleanup removing a row
// it has no claim to) must use this and treat an incomplete tx as unknown.
func GetVerifiedTxs(ctx context.Context, txHashes [][32]byte) (map[[32]byte]*wire.MsgTx, [][32]byte, error) {
	if len(txHashes) == 0 {
		return nil, nil, nil
	}
	chainTxs, err := GetTxsByHashes(ctx, txHashes)
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, nil, fmt.Errorf("error getting txs to verify; %w", err)
	}
	txInputs, err := GetTxInputsByHashesUncapped(ctx, txHashes)
	if err != nil {
		return nil, nil, fmt.Errorf("error getting tx inputs to verify; %w", err)
	}
	txOutputs, err := GetTxOutputsByHashesUncapped(ctx, txHashes)
	if err != nil {
		return nil, nil, fmt.Errorf("error getting tx outputs to verify; %w", err)
	}
	sort.Slice(txInputs, func(i, j int) bool { return txInputs[i].Index < txInputs[j].Index })
	sort.Slice(txOutputs, func(i, j int) bool { return txOutputs[i].Index < txOutputs[j].Index })
	var msgTxs = make(map[[32]byte]*wire.MsgTx, len(chainTxs))
	for _, chainTx := range chainTxs {
		msgTxs[chainTx.TxHash] = &wire.MsgTx{Version: chainTx.Version, LockTime: chainTx.LockTime}
	}
	// Rows are appended in index order; one out of place (a gap or a
	// repeat) marks its tx broken.
	var broken = make(map[[32]byte]bool)
	for _, txInput := range txInputs {
		msgTx, ok := msgTxs[txInput.TxHash]
		if !ok {
			continue
		}
		if txInput.Index != uint32(len(msgTx.TxIn)) {
			broken[txInput.TxHash] = true
			continue
		}
		msgTx.TxIn = append(msgTx.TxIn, &wire.TxIn{
			PreviousOutPoint: wire.OutPoint{Hash: txInput.PrevHash, Index: txInput.PrevIndex},
			SignatureScript:  txInput.UnlockScript,
			Sequence:         txInput.Sequence,
		})
	}
	for _, txOutput := range txOutputs {
		msgTx, ok := msgTxs[txOutput.TxHash]
		if !ok {
			continue
		}
		if txOutput.Index != uint32(len(msgTx.TxOut)) {
			broken[txOutput.TxHash] = true
			continue
		}
		msgTx.TxOut = append(msgTx.TxOut, &wire.TxOut{Value: txOutput.Value, PkScript: txOutput.LockScript})
	}
	var verified = make(map[[32]byte]*wire.MsgTx, len(txHashes))
	var incomplete [][32]byte
	var done = make(map[[32]byte]bool, len(txHashes))
	for _, txHash := range txHashes {
		if done[txHash] {
			continue
		}
		done[txHash] = true
		msgTx, ok := msgTxs[txHash]
		if !ok || broken[txHash] || len(msgTx.TxIn) == 0 || len(msgTx.TxOut) == 0 || msgTx.TxHash() != txHash {
			incomplete = append(incomplete, txHash)
			continue
		}
		verified[txHash] = msgTx
	}
	return verified, incomplete, nil
}
