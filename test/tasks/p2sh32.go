package tasks

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jchavannes/btcd/chaincfg/chainhash"
	"github.com/jchavannes/btcd/txscript"
	"github.com/jchavannes/btcd/wire"
	"github.com/memocash/index/db/client"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/db/item/db"
	dbMemo "github.com/memocash/index/db/item/memo"
	"github.com/memocash/index/graph/attach"
	"github.com/memocash/index/graph/model"
	"github.com/memocash/index/graph/sub"
	act_maint "github.com/memocash/index/node/act/maint"
	"github.com/memocash/index/node/obj/saver"
	"github.com/memocash/index/ref/bitcoin/memo"
	"github.com/memocash/index/ref/bitcoin/tx/cashtoken"
	"github.com/memocash/index/ref/bitcoin/tx/script"
	"github.com/memocash/index/ref/bitcoin/util/testing/test_tx"
	"github.com/memocash/index/ref/bitcoin/wallet"
	"github.com/memocash/index/ref/dbi"
	"github.com/memocash/index/test/suite"
)

// P2sh32 is an end-to-end test of P2SH address histories against real queue
// shards. A P2SH spend is filed under the address of the output it spends,
// P2SH20 or P2SH32, whichever order the two txs are saved in, so each
// address key holds exactly that address's outputs and spends and the two
// addresses of one redeem script are separate. Covers the saver, the read
// side (lock txs, the Address scalar, the address subscription, memo), the
// backfill with its stray removal, and the listener behaviour the
// subscriptions rely on.
var P2sh32 = suite.Test{
	Name: TestP2sh32,
	Test: func(r *suite.TestRequest) error {
		s := p2sh32State{
			ctx:     context.Background(),
			txSaver: saver.NewCombinedTx(false),
			suite:   r.Suite,
		}
		for _, txSaver := range s.txSaver.Savers {
			if addressSaver, ok := txSaver.(*saver.Address); ok {
				s.addrSaver = addressSaver
			}
		}
		if s.addrSaver == nil {
			return fmt.Errorf("error combined saver has no address saver")
		}
		return s.run()
	},
}

type p2sh32State struct {
	ctx       context.Context
	txSaver   *saver.CombinedTx
	addrSaver *saver.Address
	suite     *suite.Suite
	nextFund  uint32
}

func (s *p2sh32State) save(txs ...*wire.MsgTx) error {
	block := dbi.WireBlockToBlock(memo.GetBlockFromTxs(txs, nil))
	if err := s.txSaver.SaveTxs(s.ctx, block); err != nil {
		return fmt.Errorf("error saving txs; %w", err)
	}
	return nil
}

func lockP2pkh(pkHash []byte) []byte {
	return append(append([]byte{txscript.OP_DUP, txscript.OP_HASH160, txscript.OP_DATA_20}, pkHash...),
		txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
}

func lockP2sh32(redeemScript []byte) []byte {
	_, addr32 := wallet.GetP2shAddrsFromRedeemScript(redeemScript)
	return append(append([]byte{txscript.OP_HASH256, txscript.OP_DATA_32}, addr32[:]...), txscript.OP_EQUAL)
}

func lockP2sh20(redeemScript []byte) []byte {
	p2sh, _ := wallet.GetP2shAddrsFromRedeemScript(redeemScript)
	return append(append([]byte{txscript.OP_HASH160, txscript.OP_DATA_20}, p2sh[1:21]...), txscript.OP_EQUAL)
}

// unlockP2sh builds the unlock script of a P2SH spend: the redeem script as
// the final push (the same shape whether the output was P2SH20 or P2SH32).
func unlockP2sh(redeemScript []byte) []byte {
	unlock, _ := txscript.NewScriptBuilder().AddData(redeemScript).Script()
	return unlock
}

func spendTx(prevHash chainhash.Hash, prevIndex uint32, unlock []byte, outputs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&prevHash, prevIndex), unlock))
	for _, output := range outputs {
		tx.AddTxOut(output)
	}
	return tx
}

func txHashes(txs ...*wire.MsgTx) [][32]byte {
	var hashes = make([][32]byte, len(txs))
	for i, tx := range txs {
		hashes[i] = tx.TxHash()
	}
	return hashes
}

func (s *p2sh32State) lockTxHashes(address model.Address, start *model.Tx, limit uint32) ([][32]byte, error) {
	var txsField = attach.Field{Name: "txs", Arguments: map[string]interface{}{}, Fields: []attach.Field{{Name: "hash"}}}
	if start != nil {
		txsField.Arguments["start"] = time.Time(start.Seen).Format(time.RFC3339Nano)
		txsField.Arguments["tx"] = chainhash.Hash(start.Hash).String()
	}
	if limit > 0 {
		txsField.Arguments["limit"] = int(limit)
	}
	lock := &model.Lock{Address: address}
	if err := attach.ToLocks(s.ctx, []attach.Field{txsField}, []*model.Lock{lock}); err != nil {
		return nil, fmt.Errorf("error attaching lock txs for %s; %w", address, err)
	}
	var hashes = make([][32]byte, len(lock.Txs))
	for i, tx := range lock.Txs {
		hashes[i] = tx.Hash
	}
	return hashes, nil
}

func sameHashes(got, want [][32]byte) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func hashStrings(hashes [][32]byte) []string {
	var strs = make([]string, len(hashes))
	for i, hash := range hashes {
		strs[i] = chainhash.Hash(hash).String()
	}
	return strs
}

// resave saves txs the way a shard does when it has seen them before (a
// mempool tx confirmed in a block): with their stored seen time and the
// Saved mark.
func (s *p2sh32State) resave(txs ...*wire.MsgTx) error {
	block := dbi.WireBlockToBlock(memo.GetBlockFromTxs(txs, nil))
	txSeens, err := chain.GetTxSeens(s.ctx, txHashes(txs...))
	if err != nil {
		return fmt.Errorf("error getting tx seens for resave; %w", err)
	}
	seenTimes := addr.EarliestSeens(txSeens)
	for i := range block.Transactions {
		seen, ok := seenTimes[block.Transactions[i].Hash]
		if !ok {
			return fmt.Errorf("error resave of a tx with no seen row: %s", chainhash.Hash(block.Transactions[i].Hash))
		}
		block.Transactions[i].Seen, block.Transactions[i].Saved = seen, true
	}
	if err := s.txSaver.SaveTxs(s.ctx, block); err != nil {
		return fmt.Errorf("error resaving txs; %w", err)
	}
	return nil
}

// saveMinimal saves only the chain rows, as an index built before the
// address saver knew an address kind.
func (s *p2sh32State) saveMinimal(txs ...*wire.MsgTx) error {
	block := dbi.WireBlockToBlock(memo.GetBlockFromTxs(txs, nil))
	if err := saver.NewTxMinimal(false).SaveTxs(s.ctx, block); err != nil {
		return fmt.Errorf("error saving txs with minimal saver; %w", err)
	}
	return nil
}

// redeemScript returns a distinct trivial redeem script per n (the saver
// does not verify scripts), so each phase has addresses of its own.
func redeemScript(n byte) []byte {
	return []byte{txscript.OP_NOP, txscript.OP_1 + n}
}

func p2sh20Of(redeem []byte) wallet.LockAddr {
	p2sh, _ := wallet.GetP2shAddrsFromRedeemScript(redeem)
	return p2sh.LockAddr()
}

func p2sh32Of(redeem []byte) wallet.LockAddr {
	_, addr32 := wallet.GetP2shAddrsFromRedeemScript(redeem)
	return addr32.LockAddr()
}

// fundTx returns a tx with the given outputs, spending a made-up outpoint
// that is unique per call so every funding tx has its own hash.
func (s *p2sh32State) fundTx(outputs ...*wire.TxOut) *wire.MsgTx {
	s.nextFund++
	return spendTx(chainhash.Hash{0xfd}, s.nextFund, nil, outputs...)
}

// spendAll returns a tx spending each given outpoint with the redeem
// script's P2SH unlock.
func spendAll(redeem []byte, output *wire.TxOut, prevOuts ...wire.OutPoint) *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	for i := range prevOuts {
		tx.AddTxIn(wire.NewTxIn(&prevOuts[i], unlockP2sh(redeem)))
	}
	tx.AddTxOut(output)
	return tx
}

func outPoint(tx *wire.MsgTx, index uint32) wire.OutPoint {
	return wire.OutPoint{Hash: tx.TxHash(), Index: index}
}

func (s *p2sh32State) changeOut() *wire.TxOut {
	return wire.NewTxOut(1000, lockP2pkh(test_tx.Address2pkHash))
}

// expectHistory requires the address's rows to be exactly one per given tx:
// no missing tx, no extra tx and no second row for a tx.
func (s *p2sh32State) expectHistory(name string, address wallet.LockAddr, txs ...*wire.MsgTx) error {
	seenTxs, err := addr.GetSeenTxs(s.ctx, address, nil, 0)
	if err != nil {
		return fmt.Errorf("error getting seen txs for %s; %w", name, err)
	}
	var got = make([]string, len(seenTxs))
	for i, seenTx := range seenTxs {
		if seenTx.Addr != address {
			return fmt.Errorf("error %s: row under another address: %s", name, seenTx.Addr)
		}
		got[i] = chainhash.Hash(seenTx.TxHash).String()
	}
	want := hashStrings(txHashes(txs...))
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("error %s: history of %s is %v, want %v", name, address, got, want)
	}
	return nil
}

func (s *p2sh32State) run() error {
	for _, phase := range []func() error{
		s.runOutputAndSpend,
		s.runTwins,
		s.runAmbiguousSpend,
		s.runChildBeforeParent,
		s.runSameCall,
		s.runIncompleteSpender,
		s.runTokenPrefix,
		s.runSubscription,
		s.runMemo,
		s.runBackfill,
		s.runAudit,
		s.runPopulateAddr,
		s.runDuplicateRows,
		s.runRegistrationAck,
		s.runCancellation,
		// Last, since it stops a shard.
		s.runShardLoss,
	} {
		if err := phase(); err != nil {
			return err
		}
	}
	return nil
}

// runOutputAndSpend: a P2SH32 output is filed under its 32-byte key, and so
// is its spend; nothing is filed under the 20-byte hash of the redeem
// script. A spend that only looks P2SH files nothing.
func (s *p2sh32State) runOutputAndSpend() error {
	redeem := redeemScript(0)
	addr32, addr20 := p2sh32Of(redeem), p2sh20Of(redeem)
	// A P2PKH address nothing else in the test uses.
	lonePkHash := append([]byte{0x42}, test_tx.Address1pkHash[1:]...)
	txA := s.fundTx(wire.NewTxOut(10000, lockP2sh32(redeem)),
		wire.NewTxOut(10000, lockP2sh20(redeemScript(1))),
		wire.NewTxOut(900000, lockP2pkh(test_tx.Address1pkHash)),
		wire.NewTxOut(10000, lockP2pkh(lonePkHash)))
	if err := s.save(txA); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh32 output", addr32, txA); err != nil {
		return err
	}
	log.Printf("✓ p2sh32 output filed under its 32-byte key: %s\n", addr32)

	// GraphQL: lock.address is a CashAddr for P2SH32 and base58 for P2SH20,
	// and either string parses back to the same address.
	hashA := txA.TxHash()
	outputs := []*model.TxOutput{{Hash: model.Hash(hashA), Index: 0}, {Hash: model.Hash(hashA), Index: 1}, {Hash: model.Hash(hashA), Index: 2}}
	fields := []attach.Field{{Name: "script"}, {Name: "lock", Fields: []attach.Field{{Name: "address"}}}}
	if err := attach.ToOutputs(s.ctx, fields, outputs); err != nil {
		return fmt.Errorf("error attaching outputs; %w", err)
	}
	for i, want := range []string{addr32.String(), p2sh20Of(redeemScript(1)).String(), test_tx.Address1String} {
		if outputs[i].Lock == nil || outputs[i].Lock.Address.String() != want {
			return fmt.Errorf("error output %d lock mismatch: %+v, want %s", i, outputs[i].Lock, want)
		}
		parsed, err := model.UnmarshalAddress(want)
		if err != nil || parsed != outputs[i].Lock.Address {
			return fmt.Errorf("error address scalar round trip for %s: %+v %v", want, parsed, err)
		}
	}
	// A 256-bit P2SH CashAddr: "bitcoincash:" + 53 payload chars + 8 checksum chars.
	if str := outputs[0].Lock.Address.String(); len(str) != 73 || str[:13] != "bitcoincash:p" {
		return fmt.Errorf("error p2sh32 address is not a 256-bit p2sh cash address: %s", str)
	}
	log.Printf("✓ graphql lock addresses: %s, %s, %s\n", outputs[0].Lock.Address, outputs[1].Lock.Address, outputs[2].Lock.Address)

	resolved := s.addrSaver.P2shSpendResolved
	txB := spendAll(redeem, s.changeOut(), outPoint(txA, 0))
	if err := s.save(txB); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh32 spend", addr32, txA, txB); err != nil {
		return err
	}
	if err := s.expectHistory("20-byte hash of a script only locked as p2sh32", addr20); err != nil {
		return err
	}
	if s.addrSaver.P2shSpendResolved != resolved+1 {
		return fmt.Errorf("error expected one spend resolved from its output, counter went %d -> %d",
			resolved, s.addrSaver.P2shSpendResolved)
	}
	// The graph read side: the lock's txs are its own key, in time order.
	got, err := s.lockTxHashes(model.Address(addr32), nil, 0)
	if err != nil {
		return err
	}
	if want := txHashes(txA, txB); !sameHashes(got, want) {
		return fmt.Errorf("error lock txs of %s: %v, want %v", addr32, hashStrings(got), hashStrings(want))
	}
	got, err = s.lockTxHashes(model.Address(addr20), nil, 0)
	if err != nil {
		return err
	}
	if len(got) != 0 {
		return fmt.Errorf("error lock txs of the unused p2sh20 form: %v, want none", hashStrings(got))
	}
	log.Printf("✓ spend of a p2sh32 output filed under the 32-byte key, nothing under the 20-byte hash\n")

	// A P2SH-shaped unlock spending a P2PKH output is not a P2SH spend.
	fake := redeemScript(2)
	txM := spendAll(fake, s.changeOut(), outPoint(txA, 3))
	if err := s.save(txM); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh20 form of a misdetected spend", p2sh20Of(fake)); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh32 form of a misdetected spend", p2sh32Of(fake)); err != nil {
		return err
	}
	if err := s.expectHistory("p2pkh output spent by a p2sh-shaped unlock",
		wallet.GetAddrFromPkHash(lonePkHash).LockAddr(), txA); err != nil {
		return err
	}
	log.Printf("✓ a p2sh-shaped spend of a non-p2sh output is filed under no address\n")
	return nil
}

// runTwins: one redeem script locked both ways. Each address's history is
// its own output tx and spend tx; one tx spending both appears once in
// each.
func (s *p2sh32State) runTwins() error {
	redeem := redeemScript(3)
	addr20, addr32 := p2sh20Of(redeem), p2sh32Of(redeem)
	fund20 := s.fundTx(wire.NewTxOut(5000, lockP2sh20(redeem)))
	fund32 := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	if err := s.save(fund20, fund32); err != nil {
		return err
	}
	spend20 := spendAll(redeem, s.changeOut(), outPoint(fund20, 0))
	spend32 := spendAll(redeem, wire.NewTxOut(2000, lockP2pkh(test_tx.Address3pkHash)), outPoint(fund32, 0))
	if err := s.save(spend20); err != nil {
		return err
	}
	if err := s.save(spend32); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh20 twin", addr20, fund20, spend20); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh32 twin", addr32, fund32, spend32); err != nil {
		return err
	}
	log.Printf("✓ twins: the p2sh20 and p2sh32 addresses of one script keep separate histories\n")

	redeemBoth := redeemScript(4)
	fundBoth := s.fundTx(wire.NewTxOut(5000, lockP2sh20(redeemBoth)), wire.NewTxOut(5000, lockP2sh32(redeemBoth)))
	if err := s.save(fundBoth); err != nil {
		return err
	}
	spendBoth := spendAll(redeemBoth, s.changeOut(), outPoint(fundBoth, 0), outPoint(fundBoth, 1))
	if err := s.save(spendBoth); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh20 twin spent with its twin", p2sh20Of(redeemBoth), fundBoth, spendBoth); err != nil {
		return err
	}
	if err := s.expectHistory("p2sh32 twin spent with its twin", p2sh32Of(redeemBoth), fundBoth, spendBoth); err != nil {
		return err
	}
	log.Printf("✓ one tx spending both twins appears once in each history\n")
	return nil
}

// sigSizedUnlock is a P2SH unlock whose argument is one 64-byte push, the
// size of a signature, followed by the redeem script: the shape of a P2PKH
// spend when the script is 33 bytes long.
func sigSizedUnlock(redeem []byte) []byte {
	unlock := append([]byte{64}, make([]byte, 64)...)
	return append(append(unlock, byte(len(redeem))), redeem...)
}

// runAmbiguousSpend: a P2SH spend whose unlock script has the shape of a
// P2PKH spend (a signature-sized push, then a 33-byte push) is still filed
// under the P2SH output it spends, for both widths and both save orders. So
// is one whose redeem script even has a public key's encoding; and a real
// P2PKH spend with such a key stays under its P2PKH address.
func (s *p2sh32State) runAmbiguousSpend() error {
	// 33 bytes, no key encoding: 31 NOPs, DROP, TRUE.
	notKey := append(bytes.Repeat([]byte{txscript.OP_NOP}, 31), txscript.OP_DROP, txscript.OP_TRUE)
	for i, lock := range []func([]byte) []byte{lockP2sh20, lockP2sh32} {
		for _, childFirst := range []bool{false, true} {
			// A key's encoding (33 bytes starting 02) that parses as a
			// script: push two bytes, then NOPs. Distinct per case.
			keyLike := append([]byte{0x02, byte(i), boolByte(childFirst)}, bytes.Repeat([]byte{txscript.OP_NOP}, 30)...)
			if kind, _ := wallet.ClassifyUnlockScript(sigSizedUnlock(keyLike)); kind != wallet.UnlockAmbiguous {
				return fmt.Errorf("error expected the key-like redeem script to make an ambiguous unlock, got kind %d", kind)
			}
			// The non-key script, made distinct per case in its first bytes.
			notKeyCase := append([]byte{txscript.OP_1 + byte(i), txscript.OP_DROP, txscript.OP_1 + boolByte(childFirst), txscript.OP_DROP}, notKey[4:]...)
			for _, redeem := range [][]byte{notKeyCase, keyLike} {
				address, otherAddress := p2sh20Of(redeem), p2sh32Of(redeem)
				if i == 1 {
					address, otherAddress = otherAddress, address
				}
				parent := s.fundTx(wire.NewTxOut(5000, lock(redeem)))
				child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
				child.TxIn[0].SignatureScript = sigSizedUnlock(redeem)
				first, second := parent, child
				if childFirst {
					first, second = child, parent
				}
				if err := s.save(first); err != nil {
					return err
				}
				if err := s.save(second); err != nil {
					return err
				}
				name := fmt.Sprintf("p2sh spend shaped like p2pkh (width %d, spend saved first: %t, script %x)", i, childFirst, redeem[:3])
				if err := s.expectHistory(name, address, parent, child); err != nil {
					return err
				}
				if err := s.expectHistory("other form of a "+name, otherAddress); err != nil {
					return err
				}
				// Whichever was saved first, nothing stays filed under the
				// script's hash as a key: a provisional row written while
				// the output was unknown is taken back when it arrives.
				asKey := wallet.GetAddrFromPkHash(hash160Of(redeem)).LockAddr()
				if err := s.expectHistory("p2pkh address of a "+name, asKey); err != nil {
					return err
				}
			}
		}
	}
	// The reviewer's case as written.
	{
		r := append([]byte(strings.Repeat("\x61", 31)), txscript.OP_DROP, txscript.OP_TRUE)
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		sig := append([]byte{64}, make([]byte, 64)...)
		c.TxIn[0].SignatureScript = append(append(sig, 33), r...)
		if err := s.save(p); err != nil {
			return err
		}
		if err := s.save(c); err != nil {
			return err
		}
		if err := s.expectHistory("ambiguous spend", p2sh32Of(r), p, c); err != nil {
			return err
		}
	}
	// The reviewer's key-shaped script, which consumes its pushed data and
	// its argument and leaves true, in both orders; and the provisional row
	// is counted as taken back when the spend was saved first.
	for _, childFirst := range []bool{false, true} {
		r := append(append([]byte{0x02, 0x01, 0x02 + boolByte(childFirst)}, bytes.Repeat([]byte{txscript.OP_NOP}, 27)...),
			txscript.OP_DROP, txscript.OP_DROP, txscript.OP_TRUE)
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		c.TxIn[0].SignatureScript = sigSizedUnlock(r)
		asKey := wallet.GetAddrFromPkHash(hash160Of(r)).LockAddr()
		removed := s.addrSaver.P2shKeyRowsRemoved
		first, second := p, c
		if childFirst {
			first, second = c, p
		}
		if err := s.save(first); err != nil {
			return err
		}
		if childFirst {
			// Until its output is known the spend is filed as the P2PKH
			// spend it most likely is.
			if err := s.expectHistory("provisional p2pkh row of a key-shaped spend", asKey, c); err != nil {
				return err
			}
		}
		if err := s.save(second); err != nil {
			return err
		}
		if err := s.expectHistory("key-shaped p2sh spend", p2sh32Of(r), p, c); err != nil {
			return err
		}
		if err := s.expectHistory("unrelated p2pkh address of a key-shaped p2sh spend", asKey); err != nil {
			return err
		}
		if want := removed + int64(boolByte(childFirst)); s.addrSaver.P2shKeyRowsRemoved != want {
			return fmt.Errorf("error provisional rows removed counter is %d, want %d (spend saved first: %t)",
				s.addrSaver.P2shKeyRowsRemoved, want, childFirst)
		}
	}
	// A provisional row the spender has another claim to is kept: the tx
	// also pays the key's address, or also spends a P2PKH output of the key.
	for n, alsoPays := range []bool{true, false} {
		r := append(append([]byte{0x02, 0x07, byte(n)}, bytes.Repeat([]byte{txscript.OP_NOP}, 27)...),
			txscript.OP_DROP, txscript.OP_DROP, txscript.OP_TRUE)
		keyAddr := wallet.GetAddrFromPkHash(hash160Of(r))
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		c.TxIn[0].SignatureScript = sigSizedUnlock(r)
		if alsoPays {
			c.AddTxOut(wire.NewTxOut(1000, lockP2pkh(keyAddr.GetPkHash())))
		} else {
			// A second input with the same bytes as a key, spending a P2PKH
			// output of a tx that is never saved.
			in := wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{0xee, byte(n)}, 0), sigSizedUnlock(r))
			c.AddTxIn(in)
		}
		if err := s.save(c); err != nil {
			return err
		}
		if err := s.save(p); err != nil {
			return err
		}
		if err := s.expectHistory("key-shaped p2sh spend with another claim on the key address", p2sh32Of(r), p, c); err != nil {
			return err
		}
		if err := s.expectHistory(fmt.Sprintf("p2pkh row the spender has another claim to (also pays: %t)", alsoPays),
			keyAddr.LockAddr(), c); err != nil {
			return err
		}
	}
	keyShaped := func(a, b byte) []byte {
		return append(append([]byte{0x02, a, b}, bytes.Repeat([]byte{txscript.OP_NOP}, 27)...),
			txscript.OP_DROP, txscript.OP_DROP, txscript.OP_TRUE)
	}
	// A provisional row is only taken back on proof. If the spender cannot
	// be read back whole, a missing chain row could be its other claim on
	// the address, so the row stays: here the spender really does pay the
	// key's address, or spends from it, and the chain row that says so is
	// gone when the output arrives.
	for n, lose := range []string{"only output", "last output", "second input"} {
		r := keyShaped(9, byte(n))
		key := wallet.GetAddrFromPkHash(hash160Of(r))
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		var c *wire.MsgTx
		var lost db.Object
		switch lose {
		case "only output":
			// The reviewer's case.
			c = spendAll(r, wire.NewTxOut(1000, lockP2pkh(key.GetPkHash())), outPoint(p, 0))
			lost = &chain.TxOutput{TxHash: [32]byte{}, Index: 0}
		case "last output":
			c = spendAll(r, s.changeOut(), outPoint(p, 0))
			c.AddTxOut(wire.NewTxOut(1000, lockP2pkh(key.GetPkHash())))
			lost = &chain.TxOutput{Index: 1}
		case "second input":
			c = spendAll(r, s.changeOut(), outPoint(p, 0))
			c.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{0xef, byte(n)}, 0), sigSizedUnlock(r)))
			lost = &chain.TxInput{Index: 1}
		}
		for i := range c.TxIn {
			c.TxIn[i].SignatureScript = sigSizedUnlock(r)
		}
		switch row := lost.(type) {
		case *chain.TxOutput:
			row.TxHash = c.TxHash()
		case *chain.TxInput:
			row.TxHash = c.TxHash()
		}
		if err := s.save(c); err != nil {
			return err
		}
		if err := s.expectHistory("before", key.LockAddr(), c); err != nil {
			return err
		}
		if err := db.Remove([]db.Object{lost}); err != nil {
			return err
		}
		if err := s.save(p); err != nil {
			return err
		}
		if err := s.expectHistory("real claim on the key address, spender missing its "+lose, key.LockAddr(), c); err != nil {
			return err
		}
	}
	// The output arrives in a save that also carries the spend again (the
	// reviewer's case): the spend files itself as P2SH this time, and the
	// row from its first save is still taken back.
	{
		r := keyShaped(10, 0)
		key := wallet.GetAddrFromPkHash(hash160Of(r))
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		c.TxIn[0].SignatureScript = sigSizedUnlock(r)
		if err := s.save(c); err != nil {
			return err
		}
		if err := s.save(p, c); err != nil {
			return err
		}
		if err := s.expectHistory("stale key", key.LockAddr()); err != nil {
			return err
		}
		if err := s.expectHistory("spend replayed with its output", p2sh32Of(r), p, c); err != nil {
			return err
		}
	}
	// The same when the spend alone is saved again after its output.
	{
		r := keyShaped(10, 1)
		key := wallet.GetAddrFromPkHash(hash160Of(r))
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		c.TxIn[0].SignatureScript = sigSizedUnlock(r)
		if err := s.saveMinimal(p); err != nil {
			return err
		}
		// A provisional row left by an earlier save, with the output's own
		// address save never having run.
		seen := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
		block := dbi.WireBlockToBlock(memo.GetBlockFromTxs([]*wire.MsgTx{c}, nil))
		block.Transactions[0].Seen = seen
		if err := saver.NewTxMinimal(false).SaveTxs(s.ctx, block); err != nil {
			return err
		}
		if err := db.Save([]db.Object{&addr.SeenTx{Addr: key.LockAddr(), Seen: seen, TxHash: c.TxHash()}}); err != nil {
			return err
		}
		if err := s.resave(c); err != nil {
			return err
		}
		if err := s.expectHistory("stale key after the spend is saved again", key.LockAddr()); err != nil {
			return err
		}
	}
	// The two saves overlapping: the spend has looked for its output and
	// not found it, the output is then saved completely (its check finds no
	// provisional row yet), and only then does the spend write. The spend's
	// second look, after writing, must settle it.
	{
		r := keyShaped(10, 2)
		key := wallet.GetAddrFromPkHash(hash160Of(r))
		p := s.fundTx(wire.NewTxOut(5000, lockP2sh32(r)))
		c := spendAll(r, s.changeOut(), outPoint(p, 0))
		c.TxIn[0].SignatureScript = sigSizedUnlock(r)
		block := dbi.WireBlockToBlock(memo.GetBlockFromTxs([]*wire.MsgTx{c}, nil))
		if err := saver.NewTxMinimal(false).SaveTxs(s.ctx, block); err != nil {
			return err
		}
		plan, err := s.addrSaver.Plan(s.ctx, block)
		if err != nil {
			return err
		}
		if err := s.save(p); err != nil {
			return err
		}
		if err := s.addrSaver.SavePlan(s.ctx, plan); err != nil {
			return err
		}
		if err := s.expectHistory("stale key after overlapping saves", key.LockAddr()); err != nil {
			return err
		}
		if err := s.expectHistory("spend and output saved overlapping", p2sh32Of(r), p, c); err != nil {
			return err
		}
	}
	// A real P2PKH spend whose key happens to parse as a script: its output
	// is looked up, is not P2SH, and the spend stays under the key's address.
	key := append([]byte{0x03, 0x01, 0x02}, bytes.Repeat([]byte{txscript.OP_NOP}, 30)...)
	keyAddr := wallet.GetAddrFromPkHash(hash160Of(key))
	for _, childFirst := range []bool{false, true} {
		parent := s.fundTx(wire.NewTxOut(5000, lockP2pkh(keyAddr.GetPkHash())), wire.NewTxOut(1, lockP2sh32(redeemScript(40+boolByte(childFirst)))))
		child := spendAll(key, s.changeOut(), outPoint(parent, 0))
		child.TxIn[0].SignatureScript = sigSizedUnlock(key)
		first, second := parent, child
		if childFirst {
			first, second = child, parent
		}
		if err := s.save(first); err != nil {
			return err
		}
		if err := s.save(second); err != nil {
			return err
		}
		seenTxs, err := addr.GetSeenTxs(s.ctx, keyAddr.LockAddr(), nil, 0)
		if err != nil {
			return err
		}
		var hasParent, hasChild bool
		for _, seenTx := range seenTxs {
			hasParent = hasParent || seenTx.TxHash == [32]byte(parent.TxHash())
			hasChild = hasChild || seenTx.TxHash == [32]byte(child.TxHash())
		}
		if !hasParent || !hasChild {
			return fmt.Errorf("error p2pkh spend with a script-like key not filed under its address (spend saved first: %t): output %t, spend %t",
				childFirst, hasParent, hasChild)
		}
	}
	for _, address := range []wallet.LockAddr{p2sh20Of(key), p2sh32Of(key)} {
		if err := s.expectHistory("p2sh address of a p2pkh key", address); err != nil {
			return err
		}
	}
	log.Printf("✓ a p2sh spend shaped like a p2pkh spend is filed under the output it spends and nowhere else, " +
		"both widths and save orders; a p2pkh spend with a script-like key stays p2pkh\n")
	return nil
}

// hash160Of is the 20-byte hash of a script or key.
func hash160Of(data []byte) []byte {
	p2sh := p2sh20Of(data).Addr()
	return p2sh[1:21]
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// runChildBeforeParent: the spend is saved before the output it spends, for
// each width. No row can be written for the spend until the output is
// known; the output's saver then writes it, dated by the spend's seen time.
func (s *p2sh32State) runChildBeforeParent() error {
	for i, lock := range []func([]byte) []byte{lockP2sh20, lockP2sh32} {
		redeem := redeemScript(5 + byte(i))
		address, otherAddress := p2sh20Of(redeem), p2sh32Of(redeem)
		if i == 1 {
			address, otherAddress = otherAddress, address
		}
		parent := s.fundTx(wire.NewTxOut(5000, lock(redeem)))
		child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
		deferred, forSpender := s.addrSaver.P2shSpendDeferred, s.addrSaver.P2shSpenderWritten
		if err := s.save(child); err != nil {
			return err
		}
		if err := s.expectHistory("spend saved before its output", address); err != nil {
			return err
		}
		if err := s.expectHistory("other form, spend saved before its output", otherAddress); err != nil {
			return err
		}
		if s.addrSaver.P2shSpendDeferred != deferred+1 {
			return fmt.Errorf("error expected the spend to be counted as deferred, counter went %d -> %d",
				deferred, s.addrSaver.P2shSpendDeferred)
		}
		// So the parent's seen time differs from the child's.
		time.Sleep(2 * time.Millisecond)
		if err := s.save(parent); err != nil {
			return err
		}
		if err := s.expectHistory("output saved after its spend", address, parent, child); err != nil {
			return err
		}
		if err := s.expectHistory("other form, output saved after its spend", otherAddress); err != nil {
			return err
		}
		if s.addrSaver.P2shSpenderWritten != forSpender+1 {
			return fmt.Errorf("error expected one row written for a spender, counter went %d -> %d",
				forSpender, s.addrSaver.P2shSpenderWritten)
		}
		childSeens, err := chain.GetTxSeens(s.ctx, txHashes(child))
		if err != nil || len(childSeens) != 1 {
			return fmt.Errorf("error getting the child's seen row: %v %+v", err, childSeens)
		}
		seenTxs, err := addr.GetSeenTxs(s.ctx, address, nil, 0)
		if err != nil {
			return err
		}
		for _, seenTx := range seenTxs {
			if seenTx.TxHash == [32]byte(child.TxHash()) && !seenTx.Seen.Equal(childSeens[0].Timestamp) {
				return fmt.Errorf("error spend row dated %s, want the child's seen time %s", seenTx.Seen, childSeens[0].Timestamp)
			}
		}
		if seenTxs[0].TxHash != [32]byte(child.TxHash()) {
			return fmt.Errorf("error expected the earlier-seen child first in the history of %s", address)
		}
		log.Printf("✓ spend saved before its output: filed by the output's saver under %s with the spend's seen time\n", address)
	}
	return nil
}

// runSameCall: parent and child saved in one call see each other both ways
// and still produce one row each; re-saving them adds none.
func (s *p2sh32State) runSameCall() error {
	redeem := redeemScript(7)
	parent := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
	forSpender := s.addrSaver.P2shSpenderWritten
	if err := s.save(child, parent); err != nil {
		return err
	}
	// The child filed itself; the parent's lookup must not file it again.
	if s.addrSaver.P2shSpenderWritten != forSpender {
		return fmt.Errorf("error a spend saved with its output was written a second time for the spender")
	}
	if err := s.expectHistory("output and spend saved together", p2sh32Of(redeem), parent, child); err != nil {
		return err
	}
	log.Printf("✓ output and spend saved in one call: exactly one row each\n")
	for _, txs := range [][]*wire.MsgTx{{parent}, {child}, {parent, child}} {
		if err := s.resave(txs...); err != nil {
			return err
		}
		if err := s.expectHistory("after re-save", p2sh32Of(redeem), parent, child); err != nil {
			return err
		}
	}
	if err := s.expectHistory("20-byte hash after re-save", p2sh20Of(redeem)); err != nil {
		return err
	}
	log.Printf("✓ re-saving already saved txs adds no rows\n")
	return nil
}

// runIncompleteSpender: a spender whose chain_output_input row is written
// but whose chain_tx_seen row is not (its save is still in flight, the two
// rows are on different shards). The output's saver must skip it without
// error; the spender files itself when its own save completes.
func (s *p2sh32State) runIncompleteSpender() error {
	redeem := redeemScript(8)
	address := p2sh32Of(redeem)
	parent := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
	if err := db.Save([]db.Object{&chain.OutputInput{
		PrevHash: parent.TxHash(), PrevIndex: 0, Hash: child.TxHash(), Index: 0,
	}}); err != nil {
		return fmt.Errorf("error saving lone output input row; %w", err)
	}
	if err := s.save(parent); err != nil {
		return fmt.Errorf("error saving an output whose spender has no seen row; %w", err)
	}
	if err := s.expectHistory("output with an incomplete spender", address, parent); err != nil {
		return err
	}
	if err := s.save(child); err != nil {
		return err
	}
	if err := s.expectHistory("output after its spender completed", address, parent, child); err != nil {
		return err
	}
	log.Printf("✓ a spender with no seen row is skipped without error and files itself later\n")
	return nil
}

// tokenLock puts a well-formed CashTokens prefix in front of a lock script,
// as a token-carrying output has.
func tokenLock(lockScript []byte) []byte {
	return append(cashtoken.Encode(cashtoken.Token{Category: [32]byte{0xca}, Amount: 1000}), lockScript...)
}

// runTokenPrefix: a token-carrying P2SH output, of either width, is filed
// under the address of the script behind its prefix, and so is its spend,
// in either save order. Most P2SH32 outputs on chain carry tokens.
func (s *p2sh32State) runTokenPrefix() error {
	var n byte = 20
	for _, width := range []struct {
		name string
		lock func([]byte) []byte
	}{{"p2sh20", lockP2sh20}, {"p2sh32", lockP2sh32}} {
		for _, childFirst := range []bool{false, true} {
			redeem := redeemScript(n)
			n++
			address, otherAddress := p2sh20Of(redeem), p2sh32Of(redeem)
			if width.name == "p2sh32" {
				address, otherAddress = otherAddress, address
			}
			parent := s.fundTx(wire.NewTxOut(5000, tokenLock(width.lock(redeem))))
			child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
			first, second := parent, child
			if childFirst {
				first, second = child, parent
			}
			if err := s.save(first); err != nil {
				return err
			}
			if err := s.save(second); err != nil {
				return err
			}
			name := fmt.Sprintf("token-carrying %s output (spend saved first: %t)", width.name, childFirst)
			if err := s.expectHistory(name, address, parent, child); err != nil {
				return err
			}
			if err := s.expectHistory("other form of a "+name, otherAddress); err != nil {
				return err
			}
		}
	}
	log.Printf("✓ token-carrying p2sh20 and p2sh32 outputs and their spends are filed, in either save order\n")
	return nil
}

// expectSeenTxs waits for exactly the given txs on a subscription, in any
// order, and then a short silence.
func expectSeenTxs(seenChan <-chan *addr.SeenTx, name string, txs ...*wire.MsgTx) error {
	var want = make(map[[32]byte]bool)
	for _, hash := range txHashes(txs...) {
		want[hash] = true
	}
	for len(want) > 0 {
		select {
		case seenTx, ok := <-seenChan:
			if !ok {
				return fmt.Errorf("error subscription closed waiting for %s", name)
			}
			if !want[seenTx.TxHash] {
				return fmt.Errorf("error subscription got %s waiting for %s", chainhash.Hash(seenTx.TxHash), name)
			}
			delete(want, seenTx.TxHash)
		case <-time.After(10 * time.Second):
			return fmt.Errorf("error subscription timed out waiting for %s", name)
		}
	}
	select {
	case seenTx := <-seenChan:
		return fmt.Errorf("error subscription delivered an extra tx after %s: %s", name, chainhash.Hash(seenTx.TxHash))
	case <-time.After(500 * time.Millisecond):
	}
	return nil
}

// runSubscription: an address subscription on a P2SH32 address, one key as
// for any address, delivers the output tx and the spend tx, whichever saver
// writes the spend.
func (s *p2sh32State) runSubscription() error {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	redeem, redeemLate := redeemScript(9), redeemScript(10)
	seenChan, err := addr.ListenAddrSeenTxs(ctx, []wallet.LockAddr{p2sh32Of(redeem), p2sh32Of(redeemLate)})
	if err != nil {
		return fmt.Errorf("error listening to p2sh32 addresses; %w", err)
	}
	parent := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
	if err := s.save(parent); err != nil {
		return err
	}
	if err := expectSeenTxs(seenChan, "the output tx", parent); err != nil {
		return err
	}
	if err := s.save(child); err != nil {
		return err
	}
	if err := expectSeenTxs(seenChan, "the spend tx", child); err != nil {
		return err
	}
	// The spend arrives first: nothing until the output's saver writes both.
	parentLate := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemLate)))
	childLate := spendAll(redeemLate, s.changeOut(), outPoint(parentLate, 0))
	if err := s.save(childLate); err != nil {
		return err
	}
	if err := expectSeenTxs(seenChan, "nothing for a spend saved before its output"); err != nil {
		return err
	}
	if err := s.save(parentLate); err != nil {
		return err
	}
	if err := expectSeenTxs(seenChan, "the output tx and the spend it files", parentLate, childLate); err != nil {
		return err
	}
	log.Printf("✓ address subscription on a p2sh32 address delivers outputs and spends, in either save order\n")
	// Recorded, not required: a row written again (here by re-saving the
	// output, whose saver rewrites its own row and its spender's) is
	// published again, as on master when a mempool tx is confirmed.
	if err := s.resave(parent); err != nil {
		return err
	}
	var repeats int
	for done := false; !done; {
		select {
		case <-seenChan:
			repeats++
		case <-time.After(500 * time.Millisecond):
			done = true
		}
	}
	log.Printf("· re-saving an output re-delivered %d rows to the subscription (rows are re-published when rewritten)\n", repeats)
	return nil
}

// runMemo: memo data is keyed by 20-byte address only and is unchanged. A
// P2SH32 address has no memo key: its profile is empty apart from its lock.
// A memo action is attributed from the unlock script, so one funded by a
// P2SH32 input lands on the P2SH20 address of the same redeem script (a
// known inaccuracy, as on master).
func (s *p2sh32State) runMemo() error {
	redeem := redeemScript(11)
	addr20, addr32 := p2sh20Of(redeem), p2sh32Of(redeem)
	parent := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	postScript, err := script.Post{Message: "hello from a covenant"}.Get()
	if err != nil {
		return fmt.Errorf("error building post script; %w", err)
	}
	postTx := spendAll(redeem, wire.NewTxOut(0, postScript), outPoint(parent, 0))
	if err := s.save(parent); err != nil {
		return err
	}
	if err := s.save(postTx); err != nil {
		return err
	}
	post, err := dbMemo.GetPost(s.ctx, postTx.TxHash())
	if err != nil || post == nil {
		return fmt.Errorf("error getting memo post; %v %+v", err, post)
	}
	if wallet.Addr(post.Addr).LockAddr() != addr20 {
		return fmt.Errorf("error memo post attributed to %s, want %s", wallet.Addr(post.Addr), addr20)
	}
	// A row under the zero key, which a P2SH32 address's 20-byte form is:
	// the memo topics must not be read through it.
	if err := db.Save([]db.Object{&dbMemo.AddrPost{Seen: time.Now(), TxHash: postTx.TxHash()}}); err != nil {
		return fmt.Errorf("error saving zero key post row; %w", err)
	}
	lockField := attach.Field{Name: "lock", Fields: []attach.Field{{Name: "address"}, {Name: "txs", Arguments: map[string]interface{}{}, Fields: []attach.Field{{Name: "hash"}}}}}
	fields := attach.Fields{{Name: "posts", Arguments: map[string]interface{}{}, Fields: []attach.Field{{Name: "tx_hash"}}}, lockField}
	// Twice, so a P2SH32 profile is also shown not to share another's data.
	// The P2SH20 address twice too: a repeated address is read once, so
	// each of its profiles has the post once.
	profiles := []*model.Profile{{Address: model.Address(addr32)}, {Address: model.Address(addr20)},
		{Address: model.Address(addr32)}, {Address: model.Address(addr20)}}
	if err := attach.ToMemoProfiles(s.ctx, fields, profiles); err != nil {
		return fmt.Errorf("error attaching memo profiles; %w", err)
	}
	for _, i := range []int{0, 2} {
		profile := profiles[i]
		if len(profile.Posts) != 0 || profile.Lock == nil || profile.Lock.Address != model.Address(addr32) {
			return fmt.Errorf("error p2sh32 profile %d is not empty with its own lock: %s %+v", i, profileStrings(profiles), profile.Lock)
		}
		if got, want := modelTxHashes(profile.Lock.Txs), txHashes(parent, postTx); !sameHashes(got, want) {
			return fmt.Errorf("error p2sh32 profile lock txs: %v, want %v", hashStrings(got), hashStrings(want))
		}
	}
	for _, i := range []int{1, 3} {
		if len(profiles[i].Posts) != 1 || profiles[i].Posts[0].TxHash != model.Hash(postTx.TxHash()) {
			return fmt.Errorf("error p2sh20 profile %d posts, want the one post once: %s", i, profileStrings(profiles))
		}
		if profiles[i].Lock == nil || len(profiles[i].Lock.Txs) != 0 {
			return fmt.Errorf("error p2sh20 profile lock should have no txs (the script was only locked as p2sh32): %+v", profiles[i].Lock)
		}
	}
	if keys := model.AddressesToMemoAddrs([]model.Address{model.Address(addr32), model.Address(addr20)}); len(keys) != 1 ||
		wallet.Addr(keys[0]).LockAddr() != addr20 {
		return fmt.Errorf("error memo keys of a p2sh32 and a p2sh20 address: %x", keys)
	}
	log.Printf("✓ memo: a p2sh32 address has an empty profile with its own lock; p2sh20 attribution is as on master\n")
	return nil
}

// runBackfill saves txs through the minimal saver only (chain rows, no
// address rows), plus the rows the old saver would have left for their
// spends, then runs the backfill and the stray removal.
func (s *p2sh32State) runBackfill() error {
	// Spent only as P2SH32: the old saver's row under the P2SH20 hash is a stray.
	redeemStray := redeemScript(12)
	parentStray := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemStray)))
	spendStray := spendAll(redeemStray, s.changeOut(), outPoint(parentStray, 0))
	// Spends both forms of one script: its P2SH20 row is legitimate.
	redeemTwin := redeemScript(13)
	parentTwin := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemTwin)), wire.NewTxOut(5000, lockP2sh20(redeemTwin)))
	spendTwin := spendAll(redeemTwin, s.changeOut(), outPoint(parentTwin, 0), outPoint(parentTwin, 1))
	// Spends the P2SH32 form and pays to the P2SH20 form: also legitimate.
	redeemPays := redeemScript(14)
	parentPays := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemPays)))
	spendPays := spendAll(redeemPays, wire.NewTxOut(4000, lockP2sh20(redeemPays)), outPoint(parentPays, 0))
	// Spends the P2SH32 form and pays to the P2SH20 form in an output past
	// the cap on how many of a tx's outputs one read returns: legitimate,
	// and seen, since the cleanup reads each spender whole.
	redeemLate := redeemScript(16)
	parentLate := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemLate)))
	spendLate := spendAll(redeemLate, s.changeOut(), outPoint(parentLate, 0))
	for len(spendLate.TxOut) < client.HugeLimit {
		spendLate.AddTxOut(s.changeOut())
	}
	spendLate.AddTxOut(wire.NewTxOut(4000, lockP2sh20(redeemLate)))
	// Spends the P2SH32 form and an output whose lock script resolves to no
	// address (as a CashTokens-prefixed P2SH20 output does until prefixes
	// are stripped): it may be the P2SH20 form, so its row must be kept.
	redeemOpaque := redeemScript(17)
	opaqueLock := append([]byte{0xef}, lockP2sh20(redeemOpaque)...)
	if _, err := wallet.GetLockAddrFromLockScript(opaqueLock); err == nil {
		return fmt.Errorf("error expected the prefixed lock script to resolve to no address")
	}
	parentOpaque := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemOpaque)), wire.NewTxOut(5000, opaqueLock))
	spendOpaque := spendAll(redeemOpaque, s.changeOut(), outPoint(parentOpaque, 0), outPoint(parentOpaque, 1))
	// A token-carrying P2SH32 output spent only as P2SH32: backfilled like
	// any other, and its old row is a stray too.
	redeemToken := redeemScript(18)
	parentToken := s.fundTx(wire.NewTxOut(5000, tokenLock(lockP2sh32(redeemToken))))
	spendToken := spendAll(redeemToken, s.changeOut(), outPoint(parentToken, 0))
	// Spends the bare P2SH32 form and the token-carrying P2SH20 form of one
	// script: its P2SH20 row is legitimate.
	redeemTokenTwin := redeemScript(19)
	parentTokenTwin := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemTokenTwin)),
		wire.NewTxOut(5000, tokenLock(lockP2sh20(redeemTokenTwin))))
	spendTokenTwin := spendAll(redeemTokenTwin, s.changeOut(), outPoint(parentTokenTwin, 0), outPoint(parentTokenTwin, 1))
	// Spends both forms of a 33-byte script, the P2SH20 one with a 64-byte
	// argument, which has the shape of a P2PKH spend: its P2SH20 row is
	// legitimate all the same.
	redeemShaped := append(bytes.Repeat([]byte{txscript.OP_NOP}, 30), txscript.OP_2DROP, txscript.OP_DROP, txscript.OP_TRUE)
	parentShaped := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemShaped)), wire.NewTxOut(5000, lockP2sh20(redeemShaped)))
	spendShaped := spendAll(redeemShaped, s.changeOut(), outPoint(parentShaped, 0), outPoint(parentShaped, 1))
	spendShaped.TxIn[1].SignatureScript = sigSizedUnlock(redeemShaped)
	// Legitimate rows whose proof is missing from the chain rows: a spender
	// that pays the P2SH20 form in its last output, and one that also spends
	// the P2SH20 form with its second input, each with that chain row gone.
	// A spender that does not read back whole proves nothing, so its row
	// must be kept and the spender reported as unchecked.
	redeemGoneOut, redeemGoneIn := redeemScript(47), redeemScript(48)
	parentGoneOut := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemGoneOut)))
	spendGoneOut := spendAll(redeemGoneOut, s.changeOut(), outPoint(parentGoneOut, 0))
	spendGoneOut.AddTxOut(wire.NewTxOut(1000, lockP2sh20(redeemGoneOut)))
	parentGoneIn := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemGoneIn)), wire.NewTxOut(5000, lockP2sh20(redeemGoneIn)))
	spendGoneIn := spendAll(redeemGoneIn, s.changeOut(), outPoint(parentGoneIn, 0), outPoint(parentGoneIn, 1))
	if err := s.saveMinimal(parentStray, parentTwin, parentPays, parentLate, parentOpaque, parentToken, parentTokenTwin, parentShaped,
		parentGoneOut, parentGoneIn); err != nil {
		return err
	}
	if err := s.saveMinimal(spendStray, spendTwin, spendPays, spendLate, spendOpaque, spendToken, spendTokenTwin, spendShaped,
		spendGoneOut, spendGoneIn); err != nil {
		return err
	}
	if err := db.Remove([]db.Object{
		&chain.TxOutput{TxHash: spendGoneOut.TxHash(), Index: 1},
		&chain.TxInput{TxHash: spendGoneIn.TxHash(), Index: 1},
	}); err != nil {
		return fmt.Errorf("error removing chain rows for backfill; %w", err)
	}
	txSeens, err := chain.GetTxSeens(s.ctx, txHashes(spendStray, spendTwin, spendPays, spendLate, spendOpaque, spendToken, spendTokenTwin,
		spendShaped, spendGoneOut, spendGoneIn))
	if err != nil {
		return fmt.Errorf("error getting backfill spender seens; %w", err)
	}
	seenTimes := addr.EarliestSeens(txSeens)
	var oldRows []db.Object
	for _, old := range []struct {
		redeem []byte
		tx     *wire.MsgTx
	}{{redeemStray, spendStray}, {redeemTwin, spendTwin}, {redeemPays, spendPays}, {redeemLate, spendLate},
		{redeemOpaque, spendOpaque}, {redeemToken, spendToken}, {redeemTokenTwin, spendTokenTwin}, {redeemShaped, spendShaped},
		{redeemGoneOut, spendGoneOut}, {redeemGoneIn, spendGoneIn}} {
		oldRows = append(oldRows, &addr.SeenTx{Addr: p2sh20Of(old.redeem), Seen: seenTimes[old.tx.TxHash()], TxHash: old.tx.TxHash()})
	}
	if err := db.Save(oldRows); err != nil {
		return fmt.Errorf("error saving old saver rows; %w", err)
	}
	if err := s.expectHistory("p2sh32 address before backfill", p2sh32Of(redeemStray)); err != nil {
		return err
	}
	run := func(removeStrays, dryRun bool) (*act_maint.PopulateP2sh32, error) {
		populate := act_maint.NewPopulateP2sh32(s.ctx)
		populate.RemoveStrays, populate.DryRun = removeStrays, dryRun
		populate.LogInterval = time.Millisecond
		if err := populate.Populate(true); err != nil {
			return nil, fmt.Errorf("error running populate p2sh32 (remove strays %t, dry run %t); %w", removeStrays, dryRun, err)
		}
		return populate, nil
	}
	expectP2sh32 := func(when string) error {
		for _, want := range []struct {
			redeem []byte
			txs    []*wire.MsgTx
		}{
			{redeemStray, []*wire.MsgTx{parentStray, spendStray}},
			{redeemTwin, []*wire.MsgTx{parentTwin, spendTwin}},
			{redeemPays, []*wire.MsgTx{parentPays, spendPays}},
			{redeemLate, []*wire.MsgTx{parentLate, spendLate}},
			{redeemOpaque, []*wire.MsgTx{parentOpaque, spendOpaque}},
			{redeemToken, []*wire.MsgTx{parentToken, spendToken}},
			{redeemTokenTwin, []*wire.MsgTx{parentTokenTwin, spendTokenTwin}},
			{redeemShaped, []*wire.MsgTx{parentShaped, spendShaped}},
			{redeemGoneOut, []*wire.MsgTx{parentGoneOut, spendGoneOut}},
			{redeemGoneIn, []*wire.MsgTx{parentGoneIn, spendGoneIn}},
		} {
			if err := s.expectHistory("backfilled p2sh32 address "+when, p2sh32Of(want.redeem), want.txs...); err != nil {
				return err
			}
		}
		return nil
	}
	dry, err := run(false, true)
	if err != nil {
		return err
	}
	if dry.Saved == 0 {
		return fmt.Errorf("error dry run reported nothing to save")
	}
	if err := s.expectHistory("p2sh32 address after a dry run", p2sh32Of(redeemStray)); err != nil {
		return err
	}
	populate, err := run(false, false)
	if err != nil {
		return err
	}
	if err := expectP2sh32("after populate"); err != nil {
		return err
	}
	if populate.Saved != dry.Saved || populate.Spends != dry.Spends {
		return fmt.Errorf("error dry run and real run disagree: %d/%d rows, %d/%d spends",
			dry.Saved, populate.Saved, dry.Spends, populate.Spends)
	}
	// The backfill went over every earlier phase's outputs too; it must have
	// rewritten the live saver's rows, not added differently keyed ones.
	if err := s.runBackfillMatchesLive(); err != nil {
		return err
	}
	log.Printf("✓ populate-p2sh32 wrote the output and spend rows, the same keys the live saver writes "+
		"(checked %d, p2sh32 outputs %d, spends %d, saved %d)\n", populate.Checked, populate.Found, populate.Spends, populate.Saved)

	strayDry, err := run(true, true)
	if err != nil {
		return err
	}
	// The two strays: the bare and the token-carrying P2SH32-only spends.
	if strayDry.Strays != 2 || strayDry.Removed != 0 {
		return fmt.Errorf("error stray dry run: %d strays, %d removed, want 2 and 0", strayDry.Strays, strayDry.Removed)
	}
	if err := s.expectHistory("token stray after a dry run", p2sh20Of(redeemToken), spendToken); err != nil {
		return err
	}
	// The two here, and the three spenders the ambiguous spend phase took a
	// chain row from.
	if strayDry.Unchecked != 5 {
		return fmt.Errorf("error stray dry run left %d spenders unchecked, want the five with a chain row missing", strayDry.Unchecked)
	}
	for _, kept := range []struct {
		name   string
		redeem []byte
		tx     *wire.MsgTx
	}{{"late twin output", redeemLate, spendLate}, {"unresolved lock", redeemOpaque, spendOpaque},
		{"missing last output", redeemGoneOut, spendGoneOut}, {"missing second input", redeemGoneIn, spendGoneIn}} {
		if err := s.expectHistory(kept.name+" row after a dry run", p2sh20Of(kept.redeem), kept.tx); err != nil {
			return err
		}
	}
	if err := s.expectHistory("stray after a dry run", p2sh20Of(redeemStray), spendStray); err != nil {
		return err
	}
	removal, err := run(true, false)
	if err != nil {
		return err
	}
	if removal.Strays != 2 || removal.Removed != 2 || removal.Unchecked != 5 {
		return fmt.Errorf("error stray removal: %d strays, %d removed, %d unchecked, want 2, 2 and 5",
			removal.Strays, removal.Removed, removal.Unchecked)
	}
	expectP2sh20 := func(when string) error {
		if err := s.expectHistory("stray "+when, p2sh20Of(redeemStray)); err != nil {
			return err
		}
		if err := s.expectHistory("stray of a token-carrying p2sh32 output "+when, p2sh20Of(redeemToken)); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx that also spends the token-carrying p2sh20 form "+when,
			p2sh20Of(redeemTokenTwin), spendTokenTwin); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx that also spends the p2sh20 form with a p2pkh-shaped unlock "+when,
			p2sh20Of(redeemShaped), spendShaped); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx that also spends the p2sh20 form "+when, p2sh20Of(redeemTwin), spendTwin); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx that pays to the p2sh20 form "+when, p2sh20Of(redeemPays), spendPays); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx paying the p2sh20 form past the read cap "+when,
			p2sh20Of(redeemLate), spendLate); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx spending an output with an unresolved lock "+when,
			p2sh20Of(redeemOpaque), spendOpaque); err != nil {
			return err
		}
		if err := s.expectHistory("row of a tx paying the p2sh20 form in a missing last output "+when,
			p2sh20Of(redeemGoneOut), spendGoneOut); err != nil {
			return err
		}
		return s.expectHistory("row of a tx spending the p2sh20 form with a missing second input "+when,
			p2sh20Of(redeemGoneIn), spendGoneIn)
	}
	if err := expectP2sh20("after removal"); err != nil {
		return err
	}
	log.Printf("✓ --remove-strays --dry-run reports the two strays; removal deletes them and keeps the legitimate rows, " +
		"and the rows it cannot rule out (unresolved lock, spender with a chain row missing)\n")
	again, err := run(true, false)
	if err != nil {
		return err
	}
	if again.Strays != 0 || again.Removed != 0 {
		return fmt.Errorf("error second stray removal: %d strays, %d removed, want none", again.Strays, again.Removed)
	}
	if _, err := run(false, false); err != nil {
		return err
	}
	if err := expectP2sh20("after a second run"); err != nil {
		return err
	}
	if err := expectP2sh32("after a second run"); err != nil {
		return err
	}
	if err := s.runBackfillMatchesLive(); err != nil {
		return err
	}
	log.Printf("✓ a second run of both modes changes nothing\n")

	cancelled, cancel := context.WithCancel(s.ctx)
	cancel()
	failing := act_maint.NewPopulateP2sh32(cancelled)
	failing.LogInterval = time.Millisecond
	var result = make(chan error, 1)
	go func() { result <- failing.Populate(true) }()
	select {
	case err := <-result:
		if err == nil {
			return fmt.Errorf("error expected populate with cancelled context to fail")
		}
		if failing.Saved != 0 {
			return fmt.Errorf("error populate with cancelled context saved %d rows", failing.Saved)
		}
	case <-time.After(10 * time.Second):
		return fmt.Errorf("error populate with cancelled context did not return")
	}
	log.Printf("✓ populate returns promptly on failure\n")
	return nil
}

// runBackfillMatchesLive re-checks histories the live saver wrote in the
// earlier phases: same txs, one row each.
func (s *p2sh32State) runBackfillMatchesLive() error {
	for _, n := range []byte{0, 3, 4, 6, 7, 8} {
		seenTxs, err := addr.GetSeenTxs(s.ctx, p2sh32Of(redeemScript(n)), nil, 0)
		if err != nil {
			return err
		}
		if len(seenTxs) != 2 || seenTxs[0].TxHash == seenTxs[1].TxHash {
			return fmt.Errorf("error history of the live-saved p2sh32 address %d changed under the backfill: %+v", n, seenTxs)
		}
	}
	return nil
}

// saveBlock saves txs as a confirmed block at a height, seen at the given
// time, so the audit (which walks blocks by height) reaches them.
func (s *p2sh32State) saveBlock(height int64, seen time.Time, txs ...*wire.MsgTx) error {
	header := wire.BlockHeader{Timestamp: seen, Nonce: uint32(height)}
	block := dbi.WireBlockToBlock(memo.GetBlockFromTxs(txs, &header))
	if err := s.txSaver.SaveTxs(s.ctx, block); err != nil {
		return fmt.Errorf("error saving block txs; %w", err)
	}
	if err := db.Save([]db.Object{&chain.HeightBlock{Height: height, BlockHash: header.BlockHash()}}); err != nil {
		return fmt.Errorf("error saving height block; %w", err)
	}
	return nil
}

// runAudit: the address audit finds nothing on rows the saver wrote; a row
// that is missing is reported once with which save should have written it,
// and written back with the saver's key. Rows too recent to judge, and rows
// dated by another of their tx's seen times, are not findings.
func (s *p2sh32State) runAudit() error {
	// Seen well in the past, a minute apart per block.
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	seenAt := func(height int64) time.Time { return base.Add(time.Duration(height) * time.Minute) }
	redeemA, redeemB, redeemC := redeemScript(30), redeemScript(31), redeemScript(32)
	parentA := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemA)))
	childA := spendAll(redeemA, s.changeOut(), outPoint(parentA, 0))
	parentB := s.fundTx(wire.NewTxOut(5000, lockP2sh20(redeemB)))
	childB := spendAll(redeemB, s.changeOut(), outPoint(parentB, 0))
	// Confirmed, and so seen, before the output it spends.
	parentC := s.fundTx(wire.NewTxOut(5000, tokenLock(lockP2sh32(redeemC))))
	childC := spendAll(redeemC, s.changeOut(), outPoint(parentC, 0))
	for _, blk := range []struct {
		height int64
		txs    []*wire.MsgTx
	}{{1, []*wire.MsgTx{parentA, parentB}}, {2, []*wire.MsgTx{childA, childB}}, {3, []*wire.MsgTx{childC}},
		{4, []*wire.MsgTx{parentC}}} {
		if err := s.saveBlock(blk.height, seenAt(blk.height), blk.txs...); err != nil {
			return err
		}
	}
	expectAll := func(when string) error {
		for _, want := range []struct {
			address wallet.LockAddr
			txs     []*wire.MsgTx
		}{{p2sh32Of(redeemA), []*wire.MsgTx{parentA, childA}}, {p2sh20Of(redeemB), []*wire.MsgTx{parentB, childB}},
			{p2sh32Of(redeemC), []*wire.MsgTx{parentC, childC}}} {
			if err := s.expectHistory("audited address "+when, want.address, want.txs...); err != nil {
				return err
			}
		}
		return nil
	}
	if err := expectAll("as saved"); err != nil {
		return err
	}
	runTo := func(start, end int64, dryRun bool, grace time.Duration, p2pkh bool) (*act_maint.AuditAddr, error) {
		audit := act_maint.NewAuditAddr(s.ctx)
		audit.DryRun, audit.Grace, audit.IncludeP2pkh = dryRun, grace, p2pkh
		if err := audit.Audit(start, end); err != nil {
			return nil, fmt.Errorf("error running addr audit (start %d, end %d, dry run %t, grace %s, p2pkh %t); %w",
				start, end, dryRun, grace, p2pkh, err)
		}
		return audit, nil
	}
	run := func(start int64, dryRun bool, grace time.Duration) (*act_maint.AuditAddr, error) {
		return runTo(start, -1, dryRun, grace, false)
	}
	clean, err := run(1, false, 0)
	if err != nil {
		return err
	}
	if len(clean.Findings) != 0 || clean.Blocks != 4 || clean.Txs != 6 || clean.Rows == 0 || clean.Unseen != 0 {
		return fmt.Errorf("error audit of rows the saver wrote: %s; findings %v", clean.Summary(), clean.Findings)
	}
	log.Printf("✓ audit finds nothing on rows the saver wrote (%s)\n", clean.Summary())

	// Remove a spend seen after its output, an output row, and a spend seen
	// before its output.
	row := func(address wallet.LockAddr, tx *wire.MsgTx, height int64) *addr.SeenTx {
		return &addr.SeenTx{Addr: address, Seen: seenAt(height), TxHash: tx.TxHash()}
	}
	removed := []db.Object{row(p2sh32Of(redeemA), childA, 2), row(p2sh20Of(redeemB), parentB, 1), row(p2sh32Of(redeemC), childC, 3)}
	if err := db.Remove(removed); err != nil {
		return fmt.Errorf("error removing rows for audit; %w", err)
	}
	if err := s.expectHistory("address with its spend row removed", p2sh32Of(redeemA), parentA); err != nil {
		return err
	}
	dry, err := run(1, true, 0)
	if err != nil {
		return err
	}
	if len(dry.Findings) != 3 || dry.Fixed != 0 {
		return fmt.Errorf("error audit dry run: %s; findings %v, want 3 findings and nothing fixed", dry.Summary(), dry.Findings)
	}
	for _, want := range []struct {
		address wallet.LockAddr
		tx      *wire.MsgTx
		cause   string
	}{
		{p2sh32Of(redeemA), childA, "child side"},
		{p2sh20Of(redeemB), parentB, "own address save"},
		{p2sh32Of(redeemC), childC, "parent side"},
	} {
		var matched bool
		for _, finding := range dry.Findings {
			if finding.Row.Addr != want.address || finding.Row.TxHash != [32]byte(want.tx.TxHash()) {
				continue
			}
			matched = true
			if !strings.Contains(finding.Cause(), want.cause) || !strings.Contains(finding.String(), want.address.String()) ||
				!strings.Contains(finding.String(), want.tx.TxHash().String()) || finding.TxSeenRows != 1 {
				return fmt.Errorf("error audit finding does not identify the row or its cause (%s): %s", want.cause, finding)
			}
		}
		if !matched {
			return fmt.Errorf("error audit did not report the missing row %s %s: %v", want.address, want.tx.TxHash(), dry.Findings)
		}
	}
	if err := s.expectHistory("address after an audit dry run", p2sh32Of(redeemA), parentA); err != nil {
		return err
	}
	// Too recent to judge: nothing reported, nothing written.
	graced, err := run(1, false, 24*time.Hour)
	if err != nil {
		return err
	}
	if len(graced.Findings) != 0 || graced.Recent != 3 || graced.Fixed != 0 {
		return fmt.Errorf("error audit within the grace period: %s; findings %v", graced.Summary(), graced.Findings)
	}
	// A resumed run: starts from the beginning the first time, fixes, and
	// records how far it got.
	fix, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if len(fix.Findings) != 3 || fix.Fixed != 3 {
		return fmt.Errorf("error audit fixing run: %s; findings %v, want 3 found and fixed", fix.Summary(), fix.Findings)
	}
	if err := expectAll("after the audit wrote the missing rows"); err != nil {
		return err
	}
	log.Printf("✓ audit reports each missing row once with its cause, writes it back with the saver's key, " +
		"and holds off within the grace period\n")
	again, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if len(again.Findings) != 0 || again.Blocks != 0 {
		return fmt.Errorf("error resumed audit with nothing new: %s; want no blocks and no findings", again.Summary())
	}
	// A new block with a missing row that is too recent: the checkpoint must
	// not pass it, so the next run still checks it.
	redeemD := redeemScript(33)
	parentD := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemD)))
	if err := s.saveBlock(5, seenAt(5), parentD); err != nil {
		return err
	}
	if err := db.Remove([]db.Object{row(p2sh32Of(redeemD), parentD, 5)}); err != nil {
		return fmt.Errorf("error removing row for audit; %w", err)
	}
	waiting, err := run(-1, false, 24*time.Hour)
	if err != nil {
		return err
	}
	if waiting.Blocks != 1 || waiting.Recent != 1 || len(waiting.Findings) != 0 {
		return fmt.Errorf("error resumed audit of a too recent block: %s", waiting.Summary())
	}
	later, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if later.Blocks != 1 || len(later.Findings) != 1 || later.Fixed != 1 {
		return fmt.Errorf("error resumed audit after the grace period: %s; want the held-back block checked and fixed", later.Summary())
	}
	if err := s.expectHistory("address fixed after its grace period", p2sh32Of(redeemD), parentD); err != nil {
		return err
	}
	log.Printf("✓ resumed audit checks only new blocks and does not move past rows it could not judge yet\n")
	// A tx with a second, earlier seen row: its rows are keyed by the other
	// seen time, which is not a missing row.
	if err := db.Save([]db.Object{&chain.TxSeen{TxHash: childB.TxHash(), Timestamp: seenAt(2).Add(-time.Second)}}); err != nil {
		return fmt.Errorf("error saving second seen row; %w", err)
	}
	redated, err := run(1, true, 0)
	if err != nil {
		return err
	}
	if len(redated.Findings) != 0 || redated.Redated == 0 {
		return fmt.Errorf("error audit of a tx with two seen rows: %s; findings %v", redated.Summary(), redated.Findings)
	}
	log.Printf("✓ audit accepts a row dated by another of its tx's seen times\n")

	// A confirmed tx with more outputs than one read returns, whose last
	// output's row is missing, then another block: the audit must read the
	// whole tx, repair the row and carry on to the next block.
	redeemBig, redeemNext := redeemScript(35), redeemScript(36)
	bigTx := s.fundTx(s.changeOut())
	for len(bigTx.TxOut) < client.HugeLimit {
		bigTx.AddTxOut(s.changeOut())
	}
	bigTx.AddTxOut(wire.NewTxOut(4000, lockP2sh32(redeemBig)))
	nextTx := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemNext)))
	if err := s.saveBlock(6, seenAt(6), bigTx); err != nil {
		return err
	}
	if err := s.saveBlock(7, seenAt(7), nextTx); err != nil {
		return err
	}
	if err := db.Remove([]db.Object{row(p2sh32Of(redeemBig), bigTx, 6), row(p2sh32Of(redeemNext), nextTx, 7)}); err != nil {
		return fmt.Errorf("error removing rows for audit; %w", err)
	}
	big, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if big.Blocks != 2 || len(big.Findings) != 2 || big.Fixed != 2 {
		return fmt.Errorf("error audit past a tx over the read cap: %s; findings %v", big.Summary(), big.Findings)
	}
	if err := s.expectHistory("last output of a tx over the read cap", p2sh32Of(redeemBig), bigTx); err != nil {
		return err
	}
	if err := s.expectHistory("block after a tx over the read cap", p2sh32Of(redeemNext), nextTx); err != nil {
		return err
	}
	log.Printf("✓ audit reads a tx with more outputs than one read returns in full and goes on past it\n")

	// An end beyond the tip must not checkpoint heights that have no block
	// yet: a block arriving later is still audited.
	beyond, err := runTo(-1, 20, false, 0, false)
	if err != nil {
		return err
	}
	if beyond.Blocks != 0 || beyond.Gaps != 0 {
		return fmt.Errorf("error resumed audit with an end beyond the tip: %s", beyond.Summary())
	}
	lateTx := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemScript(37))))
	if err := s.saveBlock(8, seenAt(8), lateTx); err != nil {
		return err
	}
	arrived, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if arrived.Blocks != 1 || arrived.Txs != 1 {
		return fmt.Errorf("error resumed audit after a block arrived past an earlier end: %s; want that block checked", arrived.Summary())
	}
	log.Printf("✓ audit never checkpoints past the tip: a block arriving later is checked\n")

	// Chain rows missing: a tx that cannot be read back whole cannot be
	// audited. The audit must say so and must not checkpoint past it, so the
	// history is checked once the data is back. Three blocks: a missing
	// first output (with its history row gone too), a missing input, and a
	// missing last output.
	redeemLost := redeemScript(39)
	lostOutput := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemLost)), s.changeOut())
	lostInput := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemScript(41))))
	lostTail := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemScript(42))), s.changeOut())
	for i, tx := range []*wire.MsgTx{lostOutput, lostInput, lostTail} {
		if err := s.saveBlock(int64(9+i), seenAt(int64(9+i)), tx); err != nil {
			return err
		}
	}
	lostRows := []db.Object{
		&chain.TxOutput{TxHash: lostOutput.TxHash(), Index: 0, Value: 5000, LockScript: lostOutput.TxOut[0].PkScript},
		&chain.TxInput{TxHash: lostInput.TxHash(), Index: 0, PrevHash: lostInput.TxIn[0].PreviousOutPoint.Hash,
			PrevIndex: lostInput.TxIn[0].PreviousOutPoint.Index, Sequence: lostInput.TxIn[0].Sequence},
		&chain.TxOutput{TxHash: lostTail.TxHash(), Index: 1, Value: lostTail.TxOut[1].Value, LockScript: lostTail.TxOut[1].PkScript},
	}
	if err := db.Remove(append([]db.Object{row(p2sh32Of(redeemLost), lostOutput, 9)}, lostRows...)); err != nil {
		return fmt.Errorf("error removing chain rows for audit; %w", err)
	}
	{
		// The reviewer's check, on the first of them: an explicit range.
		a := act_maint.NewAuditAddr(s.ctx)
		if err := a.Audit(9, 9); err == nil && a.Gaps == 0 && len(a.Findings) == 0 && a.Incomplete == 0 {
			return fmt.Errorf("incomplete block passed audit: %s", a.Summary())
		}
	}
	for i := 0; i < 2; i++ {
		incomplete, err := run(-1, false, 0)
		if err != nil {
			return err
		}
		if incomplete.Incomplete != 3 || incomplete.Blocks != 3 || len(incomplete.Findings) != 0 {
			return fmt.Errorf("error resumed audit over txs with missing chain rows (run %d): %s; want 3 blocks seen, 3 txs "+
				"reported incomplete, each time", i, incomplete.Summary())
		}
	}
	if err := db.Save(lostRows); err != nil {
		return fmt.Errorf("error restoring chain rows for audit; %w", err)
	}
	restored, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if restored.Incomplete != 0 || restored.Blocks != 3 || len(restored.Findings) != 1 || restored.Fixed != 1 {
		return fmt.Errorf("error resumed audit after the chain rows were restored: %s; findings %v, want the 3 blocks "+
			"checked and the one missing history row found and fixed", restored.Summary(), restored.Findings)
	}
	if err := s.expectHistory("history of a tx whose chain rows were restored", p2sh32Of(redeemLost), lostOutput); err != nil {
		return err
	}
	log.Printf("✓ audit reports txs it cannot read back whole, holds its checkpoint before them, and audits them once restored\n")

	// A block's list of txs missing an entry: the tx was never looked at, so
	// the block is not audited and the checkpoint stays before it. Three
	// blocks of three txs, missing their first, a middle and their last
	// entry; the last can only be seen from the block's recorded tx count.
	var listed [3][]*wire.MsgTx
	var lostEntries []db.Object
	for i := range listed {
		height := int64(12 + i)
		for j := 0; j < 3; j++ {
			listed[i] = append(listed[i], s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemScript(50+byte(i*3+j))))))
		}
		if err := s.saveBlock(height, seenAt(height), listed[i]...); err != nil {
			return err
		}
		heightBlock, err := chain.GetHeightBlockSingle(s.ctx, height)
		if err != nil {
			return fmt.Errorf("error getting height block for audit; %w", err)
		}
		// Only the last has a recorded count: a missing first or middle
		// entry must be seen from the indexes alone.
		if i == 2 {
			if err := db.Save([]db.Object{&chain.BlockInfo{BlockHash: heightBlock.BlockHash, TxCount: 3}}); err != nil {
				return fmt.Errorf("error saving block info for audit; %w", err)
			}
		}
		lostEntries = append(lostEntries, &chain.BlockTx{BlockHash: heightBlock.BlockHash, Index: uint32(i), TxHash: listed[i][i].TxHash()})
	}
	// The history row of the first block's unlisted tx is missing too.
	unlistedRow := row(p2sh32Of(redeemScript(50)), listed[0][0], 12)
	if err := db.Remove(append([]db.Object{unlistedRow}, lostEntries...)); err != nil {
		return fmt.Errorf("error removing block txs for audit; %w", err)
	}
	{
		// The reviewer's check, on the first of them.
		a := act_maint.NewAuditAddr(s.ctx)
		if err := a.Audit(12, 12); err == nil && a.Incomplete == 0 && a.IncompleteBlocks == 0 && a.Gaps == 0 && len(a.Findings) == 0 {
			return fmt.Errorf("missing block member passed: %s", a.Summary())
		}
	}
	for i := 0; i < 2; i++ {
		unlisted, err := run(-1, false, 0)
		if err != nil {
			return err
		}
		if unlisted.IncompleteBlocks != 3 || unlisted.Blocks != 3 || len(unlisted.Findings) != 0 {
			return fmt.Errorf("error resumed audit over blocks with unlisted txs (run %d): %s; want 3 blocks seen and reported "+
				"incomplete, each time", i, unlisted.Summary())
		}
	}
	if err := db.Save(lostEntries); err != nil {
		return fmt.Errorf("error restoring block txs for audit; %w", err)
	}
	relisted, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if relisted.IncompleteBlocks != 0 || relisted.Blocks != 3 || relisted.Txs != 9 || len(relisted.Findings) != 1 || relisted.Fixed != 1 {
		return fmt.Errorf("error resumed audit after the block txs were restored: %s; findings %v, want the 3 blocks checked "+
			"and the one missing history row found and fixed", relisted.Summary(), relisted.Findings)
	}
	// A block whose list names one tx twice in place of another: every index
	// is there and the count is right, but one tx is not in the list.
	redeemDup := redeemScript(60)
	dupMissing := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemDup)))
	dupOther := s.fundTx(s.changeOut())
	if err := s.saveBlock(15, seenAt(15), dupMissing, dupOther); err != nil {
		return err
	}
	dupBlock, err := chain.GetHeightBlockSingle(s.ctx, 15)
	if err != nil {
		return fmt.Errorf("error getting height block for audit; %w", err)
	}
	if err := db.Remove([]db.Object{row(p2sh32Of(redeemDup), dupMissing, 15)}); err != nil {
		return fmt.Errorf("error removing row for audit; %w", err)
	}
	if err := db.Save([]db.Object{
		&chain.BlockInfo{BlockHash: dupBlock.BlockHash, TxCount: 2},
		&chain.BlockTx{BlockHash: dupBlock.BlockHash, Index: 0, TxHash: dupOther.TxHash()},
	}); err != nil {
		return fmt.Errorf("error saving duplicate block tx for audit; %w", err)
	}
	{
		// The reviewer's check.
		a := act_maint.NewAuditAddr(s.ctx)
		if err := a.Audit(15, 15); err == nil && a.IncompleteBlocks == 0 && a.Incomplete == 0 && len(a.Findings) == 0 {
			return fmt.Errorf("duplicate block member passed: %s", a.Summary())
		}
	}
	for i := 0; i < 2; i++ {
		duplicated, err := run(-1, false, 0)
		if err != nil {
			return err
		}
		if duplicated.IncompleteBlocks != 1 || duplicated.Blocks != 1 || len(duplicated.Findings) != 0 {
			return fmt.Errorf("error resumed audit over a block listing a tx twice (run %d): %s; want it reported each time",
				i, duplicated.Summary())
		}
	}
	if err := db.Save([]db.Object{&chain.BlockTx{BlockHash: dupBlock.BlockHash, Index: 0, TxHash: dupMissing.TxHash()}}); err != nil {
		return fmt.Errorf("error restoring block tx for audit; %w", err)
	}
	undup, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if undup.IncompleteBlocks != 0 || undup.Blocks != 1 || undup.Txs != 2 || len(undup.Findings) != 1 || undup.Fixed != 1 {
		return fmt.Errorf("error resumed audit after the block's list was restored: %s; findings %v, want the omitted tx's "+
			"history row found and fixed", undup.Summary(), undup.Findings)
	}
	if err := s.expectHistory("history of a tx restored to its block's list", p2sh32Of(redeemDup), dupMissing); err != nil {
		return err
	}
	log.Printf("✓ audit reports a block whose list of txs is not whole, holds its checkpoint before it, and audits it once restored\n")

	// Coverage has its own progress. A P2PKH row missing from a block the
	// P2SH-only audit already passed is outside that audit, and is found by
	// the first resumed run that includes P2PKH rows.
	changeAddr := wallet.GetAddrFromPkHash(test_tx.Address2pkHash).LockAddr()
	changeRow := row(changeAddr, childA, 2)
	if err := db.Remove([]db.Object{changeRow}); err != nil {
		return fmt.Errorf("error removing p2pkh row for audit; %w", err)
	}
	p2shOnly, err := run(-1, false, 0)
	if err != nil {
		return err
	}
	if len(p2shOnly.Findings) != 0 || p2shOnly.Blocks != 0 {
		return fmt.Errorf("error p2sh-only resumed audit with a p2pkh row missing: %s; findings %v", p2shOnly.Summary(), p2shOnly.Findings)
	}
	full, err := runTo(-1, -1, false, 0, true)
	if err != nil {
		return err
	}
	if full.Blocks != 15 || len(full.Findings) != 1 || full.Findings[0].Row.Addr != changeAddr ||
		full.Findings[0].Row.TxHash != [32]byte(childA.TxHash()) || full.Fixed != 1 {
		return fmt.Errorf("error first resumed audit including p2pkh rows: %s; findings %v, want all 15 blocks and the one missing row",
			full.Summary(), full.Findings)
	}
	if existing, err := addr.GetExistingSeenTxs(s.ctx, []*addr.SeenTx{changeRow}); err != nil || len(existing) != 1 {
		return fmt.Errorf("error p2pkh row not written back by the audit: %v %v", existing, err)
	}
	fullAgain, err := runTo(-1, -1, false, 0, true)
	if err != nil {
		return err
	}
	if fullAgain.Blocks != 0 || len(fullAgain.Findings) != 0 {
		return fmt.Errorf("error second resumed audit including p2pkh rows: %s", fullAgain.Summary())
	}
	log.Printf("✓ p2sh-only and full audits keep separate progress\n")

	// A height below the tip with no block: reported, and the checkpoint
	// stays before it however often the audit runs. Last, since the gap
	// stays in the index.
	gapTx := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeemScript(38))))
	if err := s.saveBlock(17, seenAt(17), gapTx); err != nil {
		return err
	}
	for i := 0; i < 2; i++ {
		gapped, err := run(-1, false, 0)
		if err != nil {
			return err
		}
		if gapped.Gaps != 1 || gapped.Blocks != 1 {
			return fmt.Errorf("error resumed audit over a missing height (run %d): %s; want the gap reported and the block after it "+
				"checked each time", i, gapped.Summary())
		}
	}
	log.Printf("✓ audit reports a height with no block and does not checkpoint past it\n")
	// A block recorded with no txs at all is not an audited block either.
	if err := db.Save([]db.Object{&chain.HeightBlock{Height: 18, BlockHash: [32]byte{0xb1, 0x0c}}}); err != nil {
		return fmt.Errorf("error saving empty height block; %w", err)
	}
	empty, err := run(17, true, 0)
	if err != nil {
		return err
	}
	if empty.IncompleteBlocks != 1 || empty.Blocks != 2 {
		return fmt.Errorf("error audit of a block with no txs: %s; want it reported", empty.Summary())
	}
	return nil
}

// runPopulateAddr: populate-addr's inputs mode files P2SH spends like the
// live saver, through the output spent, never under the hash of the redeem
// script, and dates rows by each tx's seen time as the live saver does, so
// running it over rows the live saver wrote adds none.
func (s *p2sh32State) runPopulateAddr() error {
	redeem := redeemScript(15)
	parent := s.fundTx(wire.NewTxOut(5000, lockP2sh32(redeem)))
	child := spendAll(redeem, s.changeOut(), outPoint(parent, 0))
	if err := s.saveMinimal(parent, child); err != nil {
		return err
	}
	for _, inputs := range []bool{false, true} {
		if err := act_maint.NewPopulateAddr(s.ctx, inputs).Populate(true); err != nil {
			return fmt.Errorf("error running populate addr (inputs %t); %w", inputs, err)
		}
	}
	if err := s.expectHistory("p2sh32 address filled by populate addr", p2sh32Of(redeem), parent, child); err != nil {
		return err
	}
	// Scripts only ever locked as P2SH32 (this one, and phases 0 and 12).
	for _, n := range []byte{15, 0, 12} {
		if err := s.expectHistory("20-byte hash after populate addr", p2sh20Of(redeemScript(n))); err != nil {
			return err
		}
	}
	// A P2SH spend whose redeem script has a key's encoding (the ambiguous
	// spend phase, the two saved after their outputs) is not filed as P2PKH
	// under its script's hash by the backfill either.
	for _, width := range []byte{0, 1} {
		keyLike := append([]byte{0x02, width, 0}, bytes.Repeat([]byte{txscript.OP_NOP}, 30)...)
		if err := s.expectHistory("p2pkh address of a key-like p2sh script after populate addr",
			wallet.GetAddrFromPkHash(hash160Of(keyLike)).LockAddr()); err != nil {
			return err
		}
	}
	// Rows the live saver already wrote are rewritten, not doubled: the
	// backfill dates a row by its tx's seen time, which is part of the key.
	if err := s.runBackfillMatchesLive(); err != nil {
		return err
	}
	// And so a query of a live-saved history, whole or paged, has each tx once.
	live := model.Address(p2sh32Of(redeemScript(0)))
	whole, err := s.lockTxHashes(live, nil, 0)
	if err != nil {
		return err
	}
	if len(whole) != 2 || whole[0] == whole[1] {
		return fmt.Errorf("error lock txs after populate addr: %v, want the output and the spend once each", hashStrings(whole))
	}
	for _, limit := range []uint32{1, 2} {
		page, err := s.lockTxHashes(live, nil, limit)
		if err != nil {
			return err
		}
		if !sameHashes(page, whole[:limit]) {
			return fmt.Errorf("error lock txs page of %d after populate addr: %v, want %v", limit, hashStrings(page), hashStrings(whole[:limit]))
		}
	}
	log.Printf("✓ populate-addr files p2sh spends under the address of the output spent, dated as the live saver dates them\n")
	return nil
}

// runDuplicateRows: an address with two rows for one tx, at different seen
// times, as older data can have. A query returns the tx once, and the
// repeat does not take the place of the next tx within a limit.
func (s *p2sh32State) runDuplicateRows() error {
	address := p2sh32Of(redeemScript(45))
	base := time.Now().Add(-time.Hour)
	txX, txY, txZ := [32]byte{0xd1}, [32]byte{0xd2}, [32]byte{0xd3}
	if err := db.Save([]db.Object{
		&addr.SeenTx{Addr: address, Seen: base, TxHash: txX},
		&addr.SeenTx{Addr: address, Seen: base.Add(time.Second), TxHash: txX},
		&addr.SeenTx{Addr: address, Seen: base.Add(2 * time.Second), TxHash: txY},
		&addr.SeenTx{Addr: address, Seen: base.Add(3 * time.Second), TxHash: txX},
		&addr.SeenTx{Addr: address, Seen: base.Add(4 * time.Second), TxHash: txZ},
	}); err != nil {
		return fmt.Errorf("error saving duplicate rows; %w", err)
	}
	for limit, want := range map[uint32][][32]byte{0: {txX, txY, txZ}, 1: {txX}, 2: {txX, txY}, 3: {txX, txY, txZ}, 4: {txX, txY, txZ}} {
		got, err := s.lockTxHashes(model.Address(address), nil, limit)
		if err != nil {
			return err
		}
		if !sameHashes(got, want) {
			return fmt.Errorf("error lock txs with repeated rows, limit %d: %v, want %v", limit, hashStrings(got), hashStrings(want))
		}
	}
	// At the largest page: more rows than one read returns, one of them a
	// repeat. The page must still be full, with a limit of that size and
	// with none.
	{
		a := p2sh32Of(redeemScript(46))
		base := time.Now().Add(-time.Hour)
		var rows []db.Object
		for i := 0; i <= client.ExLargeLimit; i++ {
			n := i
			if n == 1 {
				n = 0
			}
			h := [32]byte{byte(n), byte(n >> 8)}
			rows = append(rows, &addr.SeenTx{Addr: a, Seen: base.Add(time.Duration(i) * time.Second), TxHash: h})
		}
		if err := db.Save(rows); err != nil {
			return err
		}
		for _, limit := range []uint32{client.ExLargeLimit, 0, client.ExLargeLimit + 5} {
			got, err := s.lockTxHashes(model.Address(a), nil, limit)
			if err != nil {
				return err
			}
			var distinct = make(map[[32]byte]bool)
			for _, hash := range got {
				distinct[hash] = true
			}
			if len(got) != client.ExLargeLimit || len(distinct) != client.ExLargeLimit {
				return fmt.Errorf("error limit %d: got %d hashes, %d distinct, want %d", limit, len(got), len(distinct), client.ExLargeLimit)
			}
		}
	}
	log.Printf("✓ a tx with more than one row under an address is returned once and takes one place in a limited query, " +
		"up to the largest page\n")
	return nil
}

// runRegistrationAck checks that a listener is registered on the server by
// the time Listen returns: a row saved immediately afterwards is delivered.
// Repeated so a registration that merely tends to win the race would fail.
func (s *p2sh32State) runRegistrationAck() error {
	for i := 0; i < 25; i++ {
		address := p2sh32Of([]byte{txscript.OP_6, byte(i)})
		listenCtx, cancel := context.WithCancel(s.ctx)
		seenChan, err := addr.ListenAddrSeenTxs(listenCtx, []wallet.LockAddr{address})
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to address; %w", err)
		}
		row := &addr.SeenTx{Addr: address, Seen: time.Now(), TxHash: [32]byte{byte(i), 0xac}}
		if err := db.Save([]db.Object{row}); err != nil {
			cancel()
			return fmt.Errorf("error saving seen tx; %w", err)
		}
		select {
		case seenTx, ok := <-seenChan:
			if !ok || seenTx.TxHash != row.TxHash || seenTx.Addr != address {
				cancel()
				return fmt.Errorf("error unexpected row on iteration %d: %v %+v", i, ok, seenTx)
			}
		case <-time.After(5 * time.Second):
			cancel()
			return fmt.Errorf("error row saved right after Listen returned was not delivered (iteration %d)", i)
		}
		cancel()
	}
	log.Printf("✓ a row saved immediately after Listen returns is delivered (25/25)\n")
	return nil
}

// runCancellation opens every kind of subscription, cancels them, and
// requires every goroutine of the listener chain to end: a cancelled
// subscription must leave nothing behind even though the server-side
// listener count alone cannot show a stuck forwarder.
func (s *p2sh32State) runCancellation() error {
	before := settledListenerGoroutines()
	allFields := attach.Fields{{Name: "name", Fields: []attach.Field{{Name: "name"}}}, {Name: "profile"}, {Name: "pic"},
		{Name: "following"}, {Name: "followers"}}
	pkhAddress := model.NewAddress(*wallet.GetAddrFromPkHash(test_tx.Address1pkHash))
	for i := 0; i < 5; i++ {
		used, fresh := p2sh32Of(redeemScript(0)), p2sh32Of([]byte{txscript.OP_7, byte(i)})
		// A P2SH32 address has no memo key, so it adds nothing to these.
		memoAddrs := model.AddressesToMemoAddrs([]model.Address{pkhAddress, model.Address(fresh)})
		ctx, cancel := context.WithCancel(s.ctx)
		seenChan, err := addr.ListenAddrSeenTxs(ctx, []wallet.LockAddr{used, fresh})
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to addresses for cancellation check; %w", err)
		}
		profileChan, err := new(sub.Profile).Listen(ctx, memoAddrs, allFields)
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to profiles for cancellation check; %w", err)
		}
		roomChan, err := new(sub.RoomFollow).Listen(ctx, memoAddrs, nil)
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to room follows for cancellation check; %w", err)
		}
		// Only P2SH32 addresses: no memo key at all, nothing to listen to.
		emptyProfileChan, err := new(sub.Profile).Listen(ctx, model.AddressesToMemoAddrs([]model.Address{model.Address(fresh)}), allFields)
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to profiles of a p2sh32 address; %w", err)
		}
		emptyRoomChan, err := new(sub.RoomFollow).Listen(ctx, model.AddressesToMemoAddrs([]model.Address{model.Address(fresh)}), nil)
		if err != nil {
			cancel()
			return fmt.Errorf("error listening to room follows of a p2sh32 address; %w", err)
		}
		if listenerGoroutines() <= before {
			cancel()
			return fmt.Errorf("error expected open subscriptions to add listener goroutines (baseline %d)", before)
		}
		cancel()
		for name, closed := range map[string]func() bool{
			"address":        func() bool { _, ok := <-seenChan; return !ok },
			"profile":        func() bool { _, ok := <-profileChan; return !ok },
			"room":           func() bool { _, ok := <-roomChan; return !ok },
			"p2sh32 profile": func() bool { _, ok := <-emptyProfileChan; return !ok },
			"p2sh32 room":    func() bool { _, ok := <-emptyRoomChan; return !ok },
		} {
			var done = make(chan bool, 1)
			go func() { done <- closed() }()
			select {
			case ok := <-done:
				if !ok {
					return fmt.Errorf("error %s subscription delivered an event after cancellation (cycle %d)", name, i)
				}
			case <-time.After(5 * time.Second):
				return fmt.Errorf("error %s subscription did not close after cancellation (cycle %d)", name, i)
			}
		}
	}
	// A room follow subscription cancelled while an event is waiting to be
	// read (a client that went away): its sender must end too.
	pendingCtx, cancelPending := context.WithCancel(s.ctx)
	if _, err := new(sub.RoomFollow).Listen(pendingCtx, [][25]byte{pkhAddress.Addr()}, nil); err != nil {
		cancelPending()
		return fmt.Errorf("error listening to room follows for pending event check; %w", err)
	}
	if err := db.Save([]db.Object{&dbMemo.AddrRoomFollow{
		Addr: pkhAddress.Addr(), Seen: time.Now(), TxHash: [32]byte{0xf0, 0x11}, Room: "unread",
	}}); err != nil {
		cancelPending()
		return fmt.Errorf("error saving room follow for pending event check; %w", err)
	}
	// Long enough for the event to reach the unread send.
	time.Sleep(300 * time.Millisecond)
	cancelPending()
	for deadline := time.After(5 * time.Second); ; {
		if after := listenerGoroutines(); after <= before {
			log.Printf("✓ cancelled subscriptions leave no listener goroutines behind, with or without an unread event "+
				"(%d before, %d after)\n", before, after)
			return nil
		}
		select {
		case <-deadline:
			return fmt.Errorf("error listener goroutines leaked after cancellation: %d before, %d after",
				before, listenerGoroutines())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// runShardLoss stops one queue shard while the other stays up: a merged
// listener and a subscription on a key held by the stopped shard must end,
// so the client learns it no longer sees every shard and can resubscribe,
// instead of silently missing that shard's rows. Runs last.
func (s *p2sh32State) runShardLoss() error {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	merged, err := db.ListenPrefixes(ctx, db.TopicAddrSeenTx, map[uint32][][]byte{0: {[]byte{1}}, 1: {[]byte{2}}})
	if err != nil {
		return fmt.Errorf("error listening on both shards; %w", err)
	}
	// A P2SH32 address whose seen-tx key is held by shard 0.
	var onShard0 wallet.LockAddr
	for i := 0; ; i++ {
		candidate := p2sh32Of([]byte{txscript.OP_9, byte(i)})
		if db.GetShardIdFromByte32(candidate.Bytes()) == 0 {
			onShard0 = candidate
			break
		}
	}
	seenChan, err := addr.ListenAddrSeenTxs(ctx, []wallet.LockAddr{onShard0})
	if err != nil {
		return fmt.Errorf("error listening to address on shard 0; %w", err)
	}
	// A P2PKH address whose memo keys are held by shard 0.
	var pkhOnShard0 wallet.Addr
	for i := 0; ; i++ {
		pkHash := append([]byte{byte(i)}, test_tx.Address1pkHash[1:]...)
		candidate := wallet.GetAddrFromPkHash(pkHash)
		if db.GetShardIdFromByte32(candidate[:]) == 0 {
			pkhOnShard0 = *candidate
			break
		}
	}
	nameField := attach.Fields{{Name: "name", Fields: []attach.Field{{Name: "name"}}}}
	roomChan, err := new(sub.RoomFollow).Listen(ctx, [][25]byte{pkhOnShard0}, nil)
	if err != nil {
		return fmt.Errorf("error listening to room follows on shard 0; %w", err)
	}
	profileChan, err := new(sub.Profile).Listen(ctx, [][25]byte{pkhOnShard0}, nameField)
	if err != nil {
		return fmt.Errorf("error listening to profile on shard 0; %w", err)
	}
	s.suite.Queue0.End()
	for name, out := range map[string]func() bool{
		"merged listener":          func() bool { _, ok := <-merged; return ok },
		"address subscription":     func() bool { _, ok := <-seenChan; return ok },
		"room follow subscription": func() bool { _, ok := <-roomChan; return ok },
		"profile subscription":     func() bool { _, ok := <-profileChan; return ok },
	} {
		var done = make(chan bool, 1)
		go func() { done <- out() }()
		select {
		case ok := <-done:
			if ok {
				return fmt.Errorf("error %s delivered an event after a shard stopped", name)
			}
		case <-time.After(5 * time.Second):
			return fmt.Errorf("error %s stayed open after shard 0 stopped while shard 1 is up", name)
		}
	}
	log.Printf("✓ losing one shard ends the merged listener and every subscription kind on it\n")
	return nil
}

// listenerGoroutines counts the goroutines of the subscription chain: the
// graph subscriptions, the item listener wrappers, the shard merger and the
// client streams. All of them must end when a subscription is cancelled.
func listenerGoroutines() int {
	var buf = make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var count int
	for _, stack := range strings.Split(string(buf), "\n\n") {
		for _, frame := range []string{
			"index/graph/sub.",
			"index/db/item/addr.Listen",
			"index/db/item/memo.Listen",
			"index/db/item/db.ListenPrefixes",
			"index/db/client.(*Client).Listen",
		} {
			if strings.Contains(stack, frame) {
				count++
				break
			}
		}
	}
	return count
}

// settledListenerGoroutines waits for the count to stop changing.
func settledListenerGoroutines() int {
	count := listenerGoroutines()
	for stable := 0; stable < 10; {
		time.Sleep(50 * time.Millisecond)
		if next := listenerGoroutines(); next == count {
			stable++
		} else {
			count, stable = next, 0
		}
	}
	return count
}

func profileStrings(profiles []*model.Profile) string {
	var parts []string
	for _, profile := range profiles {
		parts = append(parts, fmt.Sprintf("%s(%d posts)", profile.Address, len(profile.Posts)))
	}
	return strings.Join(parts, ", ")
}

func modelTxHashes(txs []*model.Tx) [][32]byte {
	var hashes = make([][32]byte, len(txs))
	for i, tx := range txs {
		hashes[i] = tx.Hash
	}
	return hashes
}
