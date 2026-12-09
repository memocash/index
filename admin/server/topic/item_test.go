package topic

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	"github.com/jchavannes/jgo/jutil"
	"github.com/memocash/index/db/item/addr"
	"github.com/memocash/index/db/item/db"
	"github.com/memocash/index/ref/bitcoin/wallet"
)

// Rows keyed by an address of either width render the address as its
// string form (base58 or CashAddr), not a reflect placeholder.
func TestObjectPropsLockAddr(t *testing.T) {
	addr32, _ := wallet.GetAddr32FromScriptHash(bytes.Repeat([]byte{0x22}, 32))
	legacy := wallet.GetAddrFromScriptHash(bytes.Repeat([]byte{0x11}, 20))
	seen := time.Unix(1700000000, 123456789)
	txHash := [32]byte{1, 2, 3}
	for _, lockAddr := range []wallet.LockAddr{addr32.LockAddr(), legacy.LockAddr()} {
		seenTx := &addr.SeenTx{Addr: lockAddr, Seen: seen, TxHash: txHash}
		props := objectProps(db.TopicAddrSeenTx, seenTx.GetUid(), seenTx.Serialize())
		if props["Addr"] != lockAddr.String() {
			t.Errorf("seen tx Addr rendered as %v, want %s", props["Addr"], lockAddr)
		}
		if props["TxHash"] != hex.EncodeToString(jutil.ByteReverse(txHash[:])) {
			t.Errorf("seen tx TxHash rendered as %v", props["TxHash"])
		}
		if props["Seen"] != seen.Format(time.RFC3339Nano) {
			t.Errorf("seen tx Seen rendered as %v", props["Seen"])
		}
	}
	for _, obj := range addr.NewP2shLinks(*legacy, *addr32) {
		link := obj.(*addr.P2shLink)
		props := objectProps(db.TopicAddrP2shLink, link.GetUid(), link.Serialize())
		if props["Addr"] != link.Addr.String() || props["Other"] != link.Other.String() {
			t.Errorf("link rendered as %v, want %s -> %s", props, link.Addr, link.Other)
		}
	}
}
