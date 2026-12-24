package wallet

// UnlockKind is what an unlock script, on its own, can be spending.
type UnlockKind int

const (
	// UnlockOther is neither shape below.
	UnlockOther UnlockKind = iota
	// UnlockP2pkh is a signature and a public key, and nothing a P2SH spend
	// could be.
	UnlockP2pkh
	// UnlockP2sh ends in a push that parses as a script, and is not a
	// signature and public key.
	UnlockP2sh
	// UnlockAmbiguous is both: a signature-sized push followed by a push
	// that is a well-formed public key and also parses as a script. About
	// one real P2PKH spend in twenty looks like this, and a P2SH spend can
	// be made to. Only the output spent says which it is.
	UnlockAmbiguous
)

// ClassifyUnlockScript says which kind of output an unlock script can be
// spending, and for UnlockP2pkh and UnlockAmbiguous the P2PKH address of its
// public key. The public key must be the script's final push and have a key
// encoding (33 bytes starting 02 or 03, or 65 bytes starting 04, 06 or 07):
// GetP2pkhAddrFromUnlockScript alone accepts any 33 or 65 byte push, which a
// redeem script can be.
func ClassifyUnlockScript(unlockScript []byte) (UnlockKind, *Addr) {
	p2pkhAddr, err := GetP2pkhAddrFromUnlockScript(unlockScript)
	isP2pkh := err == nil && isPubKeyPush(unlockScript[int(unlockScript[0])+1:])
	_, err = GetP2shRedeemScriptFromUnlockScript(unlockScript)
	isP2sh := err == nil
	switch {
	case isP2pkh && isP2sh:
		return UnlockAmbiguous, p2pkhAddr
	case isP2pkh:
		return UnlockP2pkh, p2pkhAddr
	case isP2sh:
		return UnlockP2sh, nil
	}
	return UnlockOther, nil
}

// isPubKeyPush reports whether b is exactly one push of an encoded public
// key.
func isPubKeyPush(b []byte) bool {
	if len(b) < 2 || len(b) != int(b[0])+1 {
		return false
	}
	switch len(b) - 1 {
	case 33:
		return b[1] == 0x02 || b[1] == 0x03
	case 65:
		return b[1] == 0x04 || b[1] == 0x06 || b[1] == 0x07
	}
	return false
}
