package wallet_test

import (
	"bytes"
	"testing"

	"github.com/memocash/index/ref/bitcoin/tx/cashtoken"
	"github.com/memocash/index/ref/bitcoin/wallet"
)

// An all-zero script hash is a valid P2SH32 address (anyone can pay to it,
// nobody can spend it). It must keep its kind through every form of the
// union: the payload alone cannot tell it from no address at all.
func TestLockAddrZeroHashP2sh32(t *testing.T) {
	var zeroHash = make([]byte, 32)
	addr32, err := wallet.GetAddr32FromScriptHash(zeroHash)
	if err != nil {
		t.Fatalf("error getting zero hash p2sh32 address; %v", err)
	}
	lockAddr := addr32.LockAddr()
	if !lockAddr.IsP2SH32() || lockAddr.IsZero() {
		t.Fatalf("zero hash p2sh32 lost its kind: p2sh32=%t zero=%t", lockAddr.IsP2SH32(), lockAddr.IsZero())
	}
	wantKey := append([]byte{wallet.AddrVersionP2SH32}, zeroHash...)
	if !bytes.Equal(lockAddr.Bytes(), wantKey) {
		t.Fatalf("zero hash p2sh32 key %x, want %x", lockAddr.Bytes(), wantKey)
	}
	fromBytes, err := wallet.GetLockAddrFromBytes(lockAddr.Bytes())
	if err != nil || fromBytes != lockAddr {
		t.Fatalf("zero hash p2sh32 bytes round trip: %+v %v", fromBytes, err)
	}
	cashAddr := lockAddr.String()
	if cashAddr != addr32.String() {
		t.Fatalf("zero hash p2sh32 string %s, want %s", cashAddr, addr32.String())
	}
	fromString, err := wallet.GetLockAddrFromString(cashAddr)
	if err != nil || fromString != lockAddr {
		t.Fatalf("zero hash p2sh32 string round trip of %s: %+v %v", cashAddr, fromString, err)
	}
	lockScript := append(append([]byte{0xaa, 0x20}, zeroHash...), 0x87)
	fromScript, err := wallet.GetLockAddrFromLockScript(lockScript)
	if err != nil || fromScript != lockAddr {
		t.Fatalf("zero hash p2sh32 lock script: %+v %v", fromScript, err)
	}
	// The zero value is still no address, and a legacy address is not p2sh32.
	if !(wallet.LockAddr{}).IsZero() || (wallet.LockAddr{}).IsP2SH32() {
		t.Fatalf("zero lock addr is not zero or claims p2sh32")
	}
	var zeroAddr wallet.Addr
	if zeroAddr.LockAddr().IsP2SH32() || !bytes.Equal(zeroAddr.LockAddr().Bytes(), make([]byte, 25)) {
		t.Fatalf("legacy zero address misclassified")
	}
}

// A well-formed CashTokens prefix is dropped before the lock script is
// resolved, for every address kind; a malformed one resolves to no address.
func TestLockAddrFromTokenLockScript(t *testing.T) {
	hash20, hash32 := bytes.Repeat([]byte{0x11}, 20), bytes.Repeat([]byte{0x22}, 32)
	prefix := cashtoken.Encode(cashtoken.Token{Category: [32]byte{1}, HasNft: true, Commitment: []byte{1, 2, 3}, Amount: 1000})
	for name, lockScript := range map[string][]byte{
		"p2pkh":  append(append([]byte{0x76, 0xa9, 0x14}, hash20...), 0x88, 0xac),
		"p2sh20": append(append([]byte{0xa9, 0x14}, hash20...), 0x87),
		"p2sh32": append(append([]byte{0xaa, 0x20}, hash32...), 0x87),
	} {
		plain, err := wallet.GetLockAddrFromLockScript(lockScript)
		if err != nil {
			t.Fatalf("%s: error resolving plain lock script; %v", name, err)
		}
		token, err := wallet.GetLockAddrFromLockScript(append(append([]byte{}, prefix...), lockScript...))
		if err != nil || token != plain {
			t.Errorf("%s: token lock script resolved to %s (%v), want %s", name, token, err, plain)
		}
		if token.IsP2SH32() != (name == "p2sh32") {
			t.Errorf("%s: token lock script resolved to the wrong kind: %s", name, token)
		}
		if _, err := wallet.GetLockAddrFromLockScript(append(append([]byte{}, prefix[:10]...), lockScript...)); err == nil {
			t.Errorf("%s: expected a malformed token prefix to resolve to no address", name)
		}
	}
}
