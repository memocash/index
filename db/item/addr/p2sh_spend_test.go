package addr

import (
	"bytes"
	"testing"
	"time"

	"github.com/jchavannes/btcd/wire"
	"github.com/memocash/index/db/item/chain"
	"github.com/memocash/index/ref/bitcoin/wallet"
)

func testLocks() (p2sh20Lock, p2sh32Lock, p2pkhLock []byte, p2sh20, p2sh32, p2pkh wallet.LockAddr) {
	hash20, hash32 := bytes.Repeat([]byte{0x11}, 20), bytes.Repeat([]byte{0x22}, 32)
	addr32, _ := wallet.GetAddr32FromScriptHash(hash32)
	p2sh20Lock = append(append([]byte{0xa9, 0x14}, hash20...), 0x87)
	p2sh32Lock = append(append([]byte{0xaa, 0x20}, hash32...), 0x87)
	p2pkhLock = append(append([]byte{0x76, 0xa9, 0x14}, hash20...), 0x88, 0xac)
	return p2sh20Lock, p2sh32Lock, p2pkhLock,
		wallet.GetAddrFromScriptHash(hash20).LockAddr(), addr32.LockAddr(), wallet.GetAddrFromPkHash(hash20).LockAddr()
}

// The child side: a saved output resolves to its address, P2SH or not; an
// unsupported lock is present with the zero address; an unsaved output is
// absent.
func TestOutputAddrs(t *testing.T) {
	p2sh20Lock, p2sh32Lock, p2pkhLock, p2sh20, p2sh32, p2pkh := testLocks()
	parent := [32]byte{1}
	addrs := outputAddrs([]*chain.TxOutput{
		{TxHash: parent, Index: 0, LockScript: p2sh20Lock},
		{TxHash: parent, Index: 1, LockScript: p2sh32Lock},
		{TxHash: parent, Index: 2, LockScript: p2pkhLock},
		{TxHash: parent, Index: 3, LockScript: []byte{0x6a, 0x01, 0x00}},
	})
	for _, test := range []struct {
		name   string
		index  uint32
		found  bool
		addr   wallet.LockAddr
		isP2sh bool
	}{
		{"p2sh20 output", 0, true, p2sh20, true},
		{"p2sh32 output", 1, true, p2sh32, true},
		{"non-p2sh lock", 2, true, p2pkh, false},
		{"unsupported lock", 3, true, wallet.LockAddr{}, false},
		{"not found", 4, false, wallet.LockAddr{}, false},
	} {
		address, found := addrs[wire.OutPoint{Hash: parent, Index: test.index}]
		if found != test.found || address != test.addr || address.IsP2SH() != test.isP2sh {
			t.Errorf("%s: got found %t addr %s p2sh %t", test.name, found, address, address.IsP2SH())
		}
	}
}

// The parent side: each saved spender of a P2SH output gets a spend dated by
// its earliest seen time; a spender with no seen row is skipped.
func TestP2shSpends(t *testing.T) {
	_, _, _, p2sh20, p2sh32, p2pkh := testLocks()
	parent, spenderA, spenderB, unseen := [32]byte{1}, [32]byte{2}, [32]byte{3}, [32]byte{4}
	early, late := time.Unix(1700000000, 5), time.Unix(1700000100, 0)
	out := func(index uint32) wire.OutPoint { return wire.OutPoint{Hash: parent, Index: index} }
	spent := func(index uint32, spender [32]byte, input uint32) *chain.OutputInput {
		return &chain.OutputInput{PrevHash: parent, PrevIndex: index, Hash: spender, Index: input}
	}
	seens := []*chain.TxSeen{
		{TxHash: spenderA, Timestamp: late}, {TxHash: spenderA, Timestamp: early},
		{TxHash: spenderB, Timestamp: late},
	}
	type want struct {
		addr   wallet.LockAddr
		txHash [32]byte
		index  uint32
		seen   time.Time
	}
	for _, test := range []struct {
		name    string
		outputs map[wire.OutPoint]wallet.LockAddr
		spent   []*chain.OutputInput
		want    []want
	}{
		{"found, earliest seen time", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh32},
			[]*chain.OutputInput{spent(0, spenderA, 3)}, []want{{p2sh32, spenderA, 3, early}}},
		{"not found (unspent)", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh32}, nil, nil},
		{"non-p2sh lock", map[wire.OutPoint]wallet.LockAddr{out(0): p2pkh},
			[]*chain.OutputInput{spent(0, spenderA, 0)}, nil},
		{"spender of an outpoint not asked for", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh32},
			[]*chain.OutputInput{spent(1, spenderA, 0)}, nil},
		{"multiple spenders of one outpoint", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh20},
			[]*chain.OutputInput{spent(0, spenderA, 0), spent(0, spenderB, 1)},
			[]want{{p2sh20, spenderA, 0, early}, {p2sh20, spenderB, 1, late}}},
		{"spender without a seen row", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh32},
			[]*chain.OutputInput{spent(0, unseen, 0), spent(0, spenderB, 0)}, []want{{p2sh32, spenderB, 0, late}}},
		{"both widths", map[wire.OutPoint]wallet.LockAddr{out(0): p2sh20, out(1): p2sh32},
			[]*chain.OutputInput{spent(0, spenderA, 0), spent(1, spenderA, 1)},
			[]want{{p2sh20, spenderA, 0, early}, {p2sh32, spenderA, 1, early}}},
	} {
		spends := p2shSpends(test.outputs, test.spent, seens)
		if len(spends) != len(test.want) {
			t.Errorf("%s: got %d spends, want %d: %+v", test.name, len(spends), len(test.want), spends)
			continue
		}
		for i, w := range test.want {
			spend := spends[i]
			if spend.Addr != w.addr || spend.TxHash != w.txHash || spend.Index != w.index || !spend.Seen.Equal(w.seen) {
				t.Errorf("%s: spend %d is %+v, want %+v", test.name, i, spend, w)
			}
			if row := spend.SeenTx(); row.Addr != w.addr || row.TxHash != w.txHash || !row.Seen.Equal(w.seen) {
				t.Errorf("%s: spend %d row is %+v", test.name, i, row)
			}
		}
	}
}
