package maint

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jchavannes/btcd/wire"
	"github.com/jchavannes/jgo/jutil"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/db/item/db"
	"github.com/memocash/index/ref/bitcoin/wallet"
	"github.com/memocash/index/ref/config"
)

// PopulateP2sh32 backfills P2SH32 address histories on an index built
// before the address saver knew P2SH32. It walks every chain_tx_output per
// shard and, for each P2SH32 output, writes the addr_seen_tx row of the
// output (dated by its tx's first-seen time) and the rows of the txs
// spending it (dated by each spender's first-seen time, through the same
// lookup the live saver's parent side uses, so it writes the same keys).
//
// With RemoveStrays the same scan removes instead of writing. The old saver
// filed every P2SH-shaped spend under the P2SH20 address of its redeem
// script, so each spend of a P2SH32 output left a row in a P2SH20 history
// it does not belong to. For each spender found, that row is removed unless
// the tx legitimately touches that P2SH20 address by the live saver's rule
// (it pays to it, or spends an output locked to it).
//
// With DryRun nothing is written, removed or checkpointed; the counters
// report what a real run would do.
//
// Both modes are idempotent and safe while the live saver runs: the rows
// written are the ones the live saver writes, and a row is only removed
// when the chain rows prove the tx does not touch the address (a tx that
// does not read back whole, or an input whose spent output is not saved,
// counts as touching it, since that cannot be ruled out). Progress is checkpointed per shard like
// populate-cash-token, separately for each mode.
type PopulateP2sh32 struct {
	Context      context.Context
	RemoveStrays bool
	DryRun       bool
	// LogInterval is how often progress is logged while running; zero means
	// the default of ten seconds.
	LogInterval time.Duration
	// checkpoints holds, per shard, the last uid whose batch was saved; the
	// published value only moves after a successful save and is only ever
	// read or replaced under mu, never mutated in place.
	checkpoints map[uint32][]byte
	// err is the first worker error of the current run, set under mu.
	err error
	mu  sync.Mutex
	// Checked is outputs scanned, Found the P2SH32 outputs among them and
	// Spends the saved spends of those.
	Checked int64
	Found   int64
	Spends  int64
	// Saved is rows written (or, on a dry run, that would be written).
	Saved int64
	// Strays is stray rows found; Removed those actually removed.
	Strays  int64
	Removed int64
	// Unchecked is spenders stray removal left alone because their chain
	// rows did not read back whole (see getP2shStrays).
	Unchecked int64
}

const populateP2sh32LogInterval = 10 * time.Second

func NewPopulateP2sh32(ctx context.Context) *PopulateP2sh32 {
	return &PopulateP2sh32{
		Context:     ctx,
		checkpoints: make(map[uint32][]byte),
	}
}

func (p *PopulateP2sh32) statusName() string {
	if p.RemoveStrays {
		return item.ProcessStatusRemoveP2shStrays
	}
	return item.ProcessStatusPopulateP2sh32
}

func (p *PopulateP2sh32) what() string {
	if p.RemoveStrays {
		return "p2sh32 stray removal"
	}
	return "p2sh32"
}

// setCheckpoint publishes a shard's checkpoint; the slice is copied so the
// caller's buffer can keep moving.
func (p *PopulateP2sh32) setCheckpoint(shard uint32, uid []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkpoints[shard] = append([]byte{}, uid...)
}

// getCheckpoint returns a private copy of a shard's checkpoint (nil if none).
func (p *PopulateP2sh32) getCheckpoint(shard uint32) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if uid, ok := p.checkpoints[shard]; ok {
		return append([]byte{}, uid...)
	}
	return nil
}

// Populate runs one worker per shard until every shard is exhausted. The
// first worker error cancels the others; Populate waits for all of them to
// stop before returning that error, so no work outlives the call.
func (p *PopulateP2sh32) Populate(newRun bool) error {
	shardConfigs := config.GetQueueShards()
	if !newRun {
		for _, shardConfig := range shardConfigs {
			syncStatus, err := item.GetProcessStatus(p.Context, uint(shardConfig.Shard), p.statusName())
			if err != nil && !client.IsMessageNotSetError(err) {
				return fmt.Errorf("error getting populate %s status; %w", p.what(), err)
			} else if syncStatus != nil {
				p.setCheckpoint(shardConfig.Shard, syncStatus.Status)
			}
		}
	}
	ctx, cancel := context.WithCancel(p.Context)
	defer cancel()
	var wg sync.WaitGroup
	for _, shardConfig := range shardConfigs {
		wg.Add(1)
		go func(shard uint32) {
			defer wg.Done()
			for {
				done, err := p.populateShardSingle(ctx, shard)
				if err != nil {
					p.recordError(fmt.Errorf("error populating %s for shard: %d; %w", p.what(), shard, err), cancel)
					return
				}
				if done {
					log.Printf("Completed populating %s for shard: %d\n", p.what(), shard)
					return
				}
				if ctx.Err() != nil {
					return
				}
			}
		}(shardConfig.Shard)
	}
	var workersDone = make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()
	logInterval := p.LogInterval
	if logInterval <= 0 {
		logInterval = populateP2sh32LogInterval
	}
	ticker := time.NewTicker(logInterval)
	defer ticker.Stop()
	for {
		select {
		case <-workersDone:
			if err := p.firstError(); err != nil {
				return err
			}
			// Workers stop quietly between pages when the caller's context
			// ends; that is not a completed backfill.
			return p.Context.Err()
		case <-ticker.C:
			p.logProgress()
		}
	}
}

// recordError keeps the first worker error and cancels the sibling workers.
func (p *PopulateP2sh32) recordError(err error, cancel context.CancelFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		p.err = err
		cancel()
	}
}

func (p *PopulateP2sh32) firstError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *PopulateP2sh32) logProgress() {
	p.mu.Lock()
	defer p.mu.Unlock()
	log.Printf("Populating %s: %d checked, %d p2sh32 outputs, %d spends, %d rows saved, %d strays, %d removed, "+
		"%d spenders left unchecked\n", p.what(), p.Checked, p.Found, p.Spends, p.Saved, p.Strays, p.Removed, p.Unchecked)
	for shard, uid := range p.checkpoints {
		log.Printf("Shard %d status: %x\n", shard, uid)
	}
}

// populateShardSingle processes one page of a shard starting after its
// published checkpoint and reports whether the shard is exhausted. The
// checkpoint is advanced locally and published only once the page's work
// and the process status row are saved.
func (p *PopulateP2sh32) populateShardSingle(ctx context.Context, shard uint32) (bool, error) {
	checkpoint := p.getCheckpoint(shard)
	txOutputs, err := chain.GetAllTxOutputs(ctx, shard, checkpoint)
	if err != nil {
		return false, fmt.Errorf("error getting tx outputs for populate p2sh32 shard: %d; %w", shard, err)
	}
	var outputs = make(map[wire.OutPoint]wallet.LockAddr)
	var seenTxAddrs = make(map[[32]byte][]wallet.LockAddr)
	for _, txOutput := range txOutputs {
		uid := txOutput.GetUid()
		if jutil.ByteGT(uid, checkpoint) {
			checkpoint = uid
		}
		address, err := wallet.GetLockAddrFromLockScript(txOutput.LockScript)
		if err != nil || !address.IsP2SH32() {
			continue
		}
		outputs[wire.OutPoint{Hash: txOutput.TxHash, Index: txOutput.Index}] = address
		seenTxAddrs[txOutput.TxHash] = append(seenTxAddrs[txOutput.TxHash], address)
	}
	// The parent side lookup of the live saver: the saved spends of these
	// outputs, dated by each spender's earliest seen time.
	spends, err := addr.GetP2shSpends(ctx, outputs)
	if err != nil {
		return false, fmt.Errorf("error getting spends for populate p2sh32 shard: %d; %w", shard, err)
	}
	var saved, strays, removed, unchecked int
	if p.RemoveStrays {
		var strayRows []db.Object
		strayRows, unchecked, err = getP2shStrays(ctx, spends)
		if err != nil {
			return false, fmt.Errorf("error getting strays for populate p2sh32 shard: %d; %w", shard, err)
		}
		strays = len(strayRows)
		if !p.DryRun {
			if err := db.Remove(strayRows); err != nil {
				return false, fmt.Errorf("error removing strays for populate p2sh32; %w", err)
			}
			removed = len(strayRows)
		}
	} else {
		objects, err := getSeenTxObjects(ctx, seenTxAddrs)
		if err != nil {
			return false, err
		}
		var written = make(map[addrTxKey]bool)
		for _, spend := range spends {
			if key := getAddrTxKey(spend.Addr, spend.TxHash); !written[key] {
				written[key] = true
				objects = append(objects, spend.SeenTx())
			}
		}
		saved = len(objects)
		if !p.DryRun {
			if err := db.Save(objects); err != nil {
				return false, fmt.Errorf("error saving objects for populate p2sh32; %w", err)
			}
		}
	}
	if !p.DryRun {
		shardStatus := item.NewProcessStatus(uint(shard), p.statusName())
		shardStatus.Status = checkpoint
		if err := shardStatus.Save(); err != nil {
			return false, fmt.Errorf("error saving populate %s process status; %w", p.what(), err)
		}
	}
	p.setCheckpoint(shard, checkpoint)
	p.mu.Lock()
	p.Checked += int64(len(txOutputs))
	p.Found += int64(len(outputs))
	p.Spends += int64(len(spends))
	p.Saved += int64(saved)
	p.Strays += int64(strays)
	p.Removed += int64(removed)
	p.Unchecked += int64(unchecked)
	p.mu.Unlock()
	return len(txOutputs) < client.HugeLimit, nil
}

// getP2shStrays returns the saved stray rows left by the given spends of
// P2SH32 outputs: for each, the row under the P2SH20 address of the redeem
// script in its unlock script, for every seen time the spender has, unless
// the spender legitimately touches that address. A tx can spend the P2SH32
// form and also pay to, or spend from, the P2SH20 form of the same script;
// that row is the P2SH20 address's own and must survive.
//
// A row is only removed when the chain rows prove the spender does not
// touch the address, so anything that cannot be established keeps it:
//
//   - The spender is read back whole and verified against its own hash
//     (chain.GetVerifiedTxs). One that does not verify has a chain row
//     missing somewhere, and that row could be the output paying the P2SH20
//     form or the input spending it. It is left alone and counted (the
//     second result).
//   - An input whose spent output is not saved, or is saved with a lock
//     script that resolves to no address, may be spending the P2SH20 form.
func getP2shStrays(ctx context.Context, spends []addr.P2shSpend) ([]db.Object, int, error) {
	if len(spends) == 0 {
		return nil, 0, nil
	}
	var spenders [][32]byte
	var isSpender = make(map[[32]byte]bool)
	for _, spend := range spends {
		if !isSpender[spend.TxHash] {
			isSpender[spend.TxHash] = true
			spenders = append(spenders, spend.TxHash)
		}
	}
	verified, incomplete, err := chain.GetVerifiedTxs(ctx, spenders)
	if err != nil {
		return nil, 0, fmt.Errorf("error getting spenders; %w", err)
	}
	txSeens, err := chain.GetTxSeens(ctx, spenders)
	if err != nil && !client.IsEntryNotFoundError(err) {
		return nil, 0, fmt.Errorf("error getting spender seen times; %w", err)
	}
	// The P2SH addresses each spender touches by the live saver's rule: its
	// outputs, plus its inputs that can be P2SH spends (including ones that
	// also look like P2PKH spends) resolved through the outputs they spend.
	type txInput struct {
		txHash [32]byte
		index  uint32
	}
	var legit = make(map[addrTxKey]bool)
	var redeemAddrs = make(map[txInput]wallet.LockAddr)
	var prevOuts []wire.OutPoint
	var prevOutInputs = make(map[wire.OutPoint][]txInput)
	for txHash, msgTx := range verified {
		for _, txOut := range msgTx.TxOut {
			if address, err := wallet.GetLockAddrFromLockScript(txOut.PkScript); err == nil {
				legit[getAddrTxKey(address, txHash)] = true
			}
		}
		for index, txIn := range msgTx.TxIn {
			redeemScript, err := wallet.GetP2shRedeemScriptFromUnlockScript(txIn.SignatureScript)
			if err != nil {
				continue
			}
			input := txInput{txHash, uint32(index)}
			p2shAddr, _ := wallet.GetP2shAddrsFromRedeemScript(redeemScript)
			redeemAddrs[input] = p2shAddr.LockAddr()
			if _, ok := prevOutInputs[txIn.PreviousOutPoint]; !ok {
				prevOuts = append(prevOuts, txIn.PreviousOutPoint)
			}
			prevOutInputs[txIn.PreviousOutPoint] = append(prevOutInputs[txIn.PreviousOutPoint], input)
		}
	}
	spentAddrs, err := addr.GetSpentOutputAddrs(ctx, prevOuts)
	if err != nil {
		return nil, 0, fmt.Errorf("error getting spent output addresses for spenders; %w", err)
	}
	for prevOut, inputs := range prevOutInputs {
		address, found := spentAddrs[prevOut]
		for _, input := range inputs {
			if found && !address.IsZero() {
				legit[getAddrTxKey(address, input.txHash)] = true
			} else {
				// The spent output is not saved, or its lock script resolves
				// to no address, so whether this input spends the P2SH20
				// form cannot be ruled out: keep its row.
				legit[getAddrTxKey(redeemAddrs[input], input.txHash)] = true
			}
		}
	}
	var candidates []*addr.SeenTx
	var isCandidate = make(map[addrTxKey]bool)
	for _, spend := range spends {
		// Only a verified spender has an entry here.
		strayAddr, ok := redeemAddrs[txInput{spend.TxHash, spend.Index}]
		key := getAddrTxKey(strayAddr, spend.TxHash)
		if !ok || legit[key] || isCandidate[key] {
			continue
		}
		isCandidate[key] = true
		for _, txSeen := range txSeens {
			if txSeen.TxHash == spend.TxHash {
				candidates = append(candidates, &addr.SeenTx{Addr: strayAddr, Seen: txSeen.Timestamp, TxHash: spend.TxHash})
			}
		}
	}
	existing, err := addr.GetExistingSeenTxs(ctx, candidates)
	if err != nil {
		return nil, 0, fmt.Errorf("error checking which stray rows exist; %w", err)
	}
	var strays = make([]db.Object, len(existing))
	for i := range existing {
		strays[i] = existing[i]
	}
	return strays, len(incomplete), nil
}

// getSeenTxObjects builds the addr_seen_tx rows for the given txs' addresses,
// dated by each tx's first-seen time.
func getSeenTxObjects(ctx context.Context, seenTxAddrs map[[32]byte][]wallet.LockAddr) ([]db.Object, error) {
	if len(seenTxAddrs) == 0 {
		return nil, nil
	}
	var txHashes = make([][32]byte, 0, len(seenTxAddrs))
	for txHash := range seenTxAddrs {
		txHashes = append(txHashes, txHash)
	}
	txSeens, err := chain.GetTxSeens(ctx, txHashes)
	if err != nil {
		return nil, fmt.Errorf("error getting tx seens for populate; %w", err)
	}
	seenTimes := addr.EarliestSeens(txSeens)
	now := time.Now()
	var objects []db.Object
	var written = make(map[addrTxKey]bool)
	for txHash, addrs := range seenTxAddrs {
		seen, ok := seenTimes[txHash]
		if !ok {
			seen = now
		}
		for _, address := range addrs {
			key := getAddrTxKey(address, txHash)
			if written[key] {
				continue
			}
			written[key] = true
			objects = append(objects, &addr.SeenTx{Addr: address, TxHash: txHash, Seen: seen})
		}
	}
	return objects, nil
}
