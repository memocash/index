package wallet_test

import (
	"bytes"
	"testing"

	"github.com/memocash/index/ref/bitcoin/wallet"
)

func TestClassifyUnlockScript(t *testing.T) {
	sig := append([]byte{71}, make([]byte, 71)...)
	push := func(data []byte) []byte { return append([]byte{byte(len(data))}, data...) }
	// A key whose bytes do not parse as a script: 0x4b pushes 75 bytes, more
	// than remain.
	plainKey := append([]byte{0x02}, bytes.Repeat([]byte{0x4b}, 32)...)
	// A key whose bytes also parse as a script: 0x02 pushes two bytes, the
	// rest are one-byte opcodes.
	scriptKey := append([]byte{0x02}, bytes.Repeat([]byte{0x61}, 32)...)
	// A 33-byte script that is no key encoding: 31 NOPs, DROP, TRUE.
	script33 := append(bytes.Repeat([]byte{0x61}, 31), 0x75, 0x51)
	uncompressed := append([]byte{0x04}, bytes.Repeat([]byte{0x4b}, 64)...)
	for _, test := range []struct {
		name   string
		unlock []byte
		kind   wallet.UnlockKind
	}{
		{"signature and key", append(append([]byte{}, sig...), push(plainKey)...), wallet.UnlockP2pkh},
		{"signature and uncompressed key", append(append([]byte{}, sig...), push(uncompressed)...), wallet.UnlockP2pkh},
		{"signature and key that parses as a script", append(append([]byte{}, sig...), push(scriptKey)...), wallet.UnlockAmbiguous},
		{"signature-sized push and a 33 byte script", append(append([]byte{}, sig...), push(script33)...), wallet.UnlockP2sh},
		{"key followed by more bytes", append(append(append([]byte{}, sig...), push(plainKey)...), 0x51), wallet.UnlockOther},
		{"redeem script only", push([]byte{0x51}), wallet.UnlockP2sh},
		{"empty", nil, wallet.UnlockOther},
	} {
		kind, p2pkhAddr := wallet.ClassifyUnlockScript(test.unlock)
		if kind != test.kind {
			t.Errorf("%s: kind %d, want %d", test.name, kind, test.kind)
		}
		if hasAddr := kind == wallet.UnlockP2pkh || kind == wallet.UnlockAmbiguous; hasAddr != (p2pkhAddr != nil) {
			t.Errorf("%s: kind %d with p2pkh address %v", test.name, kind, p2pkhAddr)
		} else if hasAddr && !p2pkhAddr.IsP2PKH() {
			t.Errorf("%s: address is not p2pkh: %s", test.name, p2pkhAddr)
		}
	}
}
