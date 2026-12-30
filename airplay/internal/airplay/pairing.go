package airplay

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"
)

// PairKeys are this PC's keys for one TV, and the secret they agreed on.
type PairKeys struct {
	Ed25519Public  ed25519.PublicKey
	Ed25519Private ed25519.PrivateKey
	SharedSecret   []byte
	// MixFairPlayKey is set if pairing asked for the secret to be mixed into
	// FairPlay's key.
	MixFairPlayKey bool
}

// PairingProtocol is one of the two kinds of pairing. HAP encrypts the control
// connection, and raw doesn't.
type PairingProtocol string

const (
	PairingProtocolHAP PairingProtocol = "hap"
	PairingProtocolRaw PairingProtocol = "raw"
)

// Tags of the values in pairing messages.
const (
	tlvMethod        = 0x00
	tlvIdentifier    = 0x01
	tlvSalt          = 0x02
	tlvPublicKey     = 0x03
	tlvProof         = 0x04
	tlvEncryptedData = 0x05
	tlvState         = 0x06
	tlvError         = 0x07
	tlvRetryDelay    = 0x08
	tlvSignature     = 0x0A
	tlvACL           = 0x12
	tlvFlags         = 0x13
)

const (
	transientFlag = 1 << 4

	pairingErrorBusy = 3
	maxBusyRetries   = 3
	maxBusyWait      = 30 // seconds

	// Values of X-Apple-HKP.
	pairingTypeLegacy        = 3
	pairingTypeTransient     = 4
	pairingTypeScreenCapture = 5

	// {"com.apple.ScreenCapture": true}, the access that new TVs want asked for.
	screenCaptureACL = "\xe1\x57com.apple.ScreenCapture\x01"

	// What the control connection's keys are made from.
	controlSalt  = "Control-Salt"
	controlRead  = "Control-Read-Encryption-Key"
	controlWrite = "Control-Write-Encryption-Key"
)

// pairingClientName is what the TV calls this PC. It goes into headers, so an
// odd name is replaced.
func pairingClientName() string {
	name, _ := os.Hostname()
	name = strings.TrimSpace(name)
	odd := func(r rune) bool { return !unicode.IsPrint(r) }
	if name == "" || !utf8.ValidString(name) || strings.ContainsFunc(name, odd) {
		return "Ferry"
	}
	return name
}

func (c *AirPlayClient) legacyOr(kind int) int {
	if c.protocol == PairingProtocolRaw || c.info.PrefersLegacyPairing() {
		return pairingTypeLegacy
	}
	return kind
}

// pairHeaders says who is pairing, and how.
func (c *AirPlayClient) pairHeaders() map[string]string {
	kind := c.legacyOr(c.pairType)
	head := map[string]string{"X-Apple-HKP": strconv.Itoa(kind)}
	if kind != pairingTypeLegacy {
		head["X-Apple-Client-Name"] = pairingClientName()
		head["X-Apple-Client-ID"] = c.PairingID
	}
	return head
}

func (c *AirPlayClient) newKeys() error {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	c.protocol = ""
	c.PairKeys = &PairKeys{Ed25519Public: public, Ed25519Private: private}
	return err
}

// Pair pairs with a TV that needs no code. That proves nothing about who the
// TV is, so it is only for one this PC has never paired with.
func (c *AirPlayClient) Pair(ctx context.Context) error { return c.pairTransient(ctx) }

// PairWithCode pairs with the code on the TV's screen, or an older TV's
// password, and nothing else. It is the only way to pair again with a TV this
// PC already knew: whatever answers at that address can claim to need no code.
func (c *AirPlayClient) PairWithCode(ctx context.Context, code string) error {
	if code == "" {
		return fmt.Errorf("%w: pairing needs its code", ErrReceiverNotAuthenticated)
	}
	c.SetPassword(code)
	c.pairedTransient = false
	if err := c.newKeys(); err != nil {
		return err
	}
	c.pairType = c.legacyOr(pairingTypeScreenCapture)
	err := c.pairSetup(ctx, code)
	if unsupportedSetup(err) {
		switch {
		case c.pairType != pairingTypeLegacy:
			c.pairType = pairingTypeLegacy
		case c.info.supportsCoreUtilsPairing():
			c.pairType = pairingTypeScreenCapture
		default:
			return err
		}
		err = c.pairSetup(ctx, code)
	}
	if err == nil {
		err = c.PairVerify(ctx)
	}
	if err == nil && c.receiver == nil {
		return fmt.Errorf("%w: it didn't say who it is", ErrReceiverNotAuthenticated)
	}
	return err
}

// StartPINDisplay makes the TV show a code.
func (c *AirPlayClient) StartPINDisplay() error {
	c.pairType = c.legacyOr(pairingTypeScreenCapture)
	head := c.pairHeaders()
	if c.pairType != pairingTypeLegacy {
		head["X-Apple-SupportedPINLengths"] = "4"
	}
	_, err := c.post("/pair-pin-start", nil, head)
	if refused(err, 453) { // the code will come up in a moment
		return nil
	}
	return err
}

func (c *AirPlayClient) pairTransient(ctx context.Context) error {
	if c.info.RequiredPairingCredential() == PairingCredentialPIN {
		return errors.New("this TV needs a code to pair")
	}
	if err := c.newKeys(); err != nil {
		return err
	}
	if err := c.findPairing(ctx); err != nil {
		return err
	}
	c.pairedTransient = true
	return nil
}

// findPairing tries the ways to pair without a code, most likely one first. A
// TV can list a way it doesn't have, so only its answers settle it.
func (c *AirPlayClient) findPairing(ctx context.Context) error {
	hap := func(kind int) error {
		c.pairType = kind
		if err := c.pairSetup(ctx, ""); err != nil {
			return err
		}
		return c.PairVerify(ctx)
	}
	legacy := func() error {
		c.pairType = pairingTypeLegacy
		key, err := c.rawPairSetup()
		if err != nil {
			return hap(pairingTypeLegacy)
		}
		return c.rawPair(key)
	}
	modern := c.info.supportsCoreUtilsPairing()
	if c.info.SupportsLegacyPairing() && !modern {
		err := hap(pairingTypeLegacy)
		if !unsupportedSetup(err) {
			return err
		}
		key, err := c.rawPairSetup()
		if err != nil {
			return err
		}
		return c.rawPair(key)
	}
	first, second := legacy, func() error { return hap(pairingTypeTransient) }
	if !modern || !c.info.SupportsTransientPairing() {
		return first()
	}
	if !c.info.PrefersLegacyPairing() {
		first, second = second, first
	}
	err := first()
	if !unsupportedSetup(err) {
		return err
	}
	return second()
}

// errSetupRefused means the TV doesn't know this kind of pairing at all.
type errSetupRefused struct{ error }

func (e errSetupRefused) Unwrap() error { return e.error }

// unsupportedSetup is narrow on purpose. A wrong code or a busy TV must reach
// the person, and never lead to another kind of pairing.
func unsupportedSetup(err error) bool {
	var refusal errSetupRefused
	return errors.As(err, &refusal)
}

// SRP-6a with the 3072-bit group of RFC 5054.
var (
	srpN, _ = new(big.Int).SetString(
		"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD1"+
			"29024E088A67CC74020BBEA63B139B22514A08798E3404DD"+
			"EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245"+
			"E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED"+
			"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3D"+
			"C2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F"+
			"83655D23DCA3AD961C62F356208552BB9ED529077096966D"+
			"670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B"+
			"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9"+
			"DE2BCBF6955817183995497CEA956AE515D2261898FA0510"+
			"15728E5A8AAAC42DAD33170D04507A33A85521ABDF1CBA64"+
			"ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7"+
			"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6B"+
			"F12FFA06D98A0864D87602733EC86A64521F2B18177B200C"+
			"BBE117577A615D6C770988C0BAD946E208E24FA074E5AB31"+
			"43DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF", 16)
	srpG = big.NewInt(5)
)

const srpSize = 384

func hash(parts ...[]byte) []byte {
	sum := sha512.Sum512(bytes.Join(parts, nil))
	return sum[:]
}

func number(b []byte) *big.Int { return new(big.Int).SetBytes(b) }

func padded(n *big.Int) []byte { return n.FillBytes(make([]byte, srpSize)) }

// pairSetup pairs with a code, or without one if it is empty.
func (c *AirPlayClient) pairSetup(ctx context.Context, code string) error {
	hello := []tlv{{tlvMethod, []byte{0}}, {tlvState, []byte{1}}}
	if code == "" {
		hello = append(hello, tlv{tlvFlags, []byte{transientFlag, 0, 0, 0}})
	}
	reply, err := c.pairHello(ctx, tlvEncode(hello...))
	if err != nil {
		return err
	}
	salt, serverPublic := reply[tlvSalt], number(reply[tlvPublicKey])
	if serverPublic.Sign() <= 0 || serverPublic.Cmp(srpN) >= 0 || code != "" && salt == nil {
		return errors.New("the TV's pairing key is invalid")
	}
	secret, err := c.proveCode(code, salt, serverPublic)
	if err != nil {
		return err
	}
	return c.exchangeKeys(secret, code != "")
}

// pairHello sends the first message until the TV is ready for the next one.
func (c *AirPlayClient) pairHello(ctx context.Context, hello []byte) (map[byte][]byte, error) {
	for try := 0; ; try++ {
		b, err := c.post("/pair-setup", hello, c.pairHeaders())
		if refused(err, 400, 404, 405, 415, 455, 501) {
			return nil, errSetupRefused{err}
		}
		if err != nil {
			return nil, err
		}
		if len(b) == 0 { // some TVs with only raw pairing do this
			return nil, errSetupRefused{errors.New("empty pairing reply")}
		}
		reply := tlvDecode(b)
		if wait := reply[tlvRetryDelay]; bytes.Equal(reply[tlvError], []byte{pairingErrorBusy}) && try < maxBusyRetries && len(wait) > 0 && len(wait) <= 8 {
			if seconds := binary.LittleEndian.Uint64(append(wait, make([]byte, 8)...)); seconds <= maxBusyWait {
				if !sleep(ctx, time.Duration(seconds)*time.Second) {
					return nil, ctx.Err()
				}
				continue
			}
		}
		return reply, pairingError(reply)
	}
}

// proveCode shows the TV that this PC knows the code, and the other way round.
func (c *AirPlayClient) proveCode(code string, salt []byte, serverPublic *big.Int) (secret []byte, err error) {
	user := []byte("Pair-Setup")
	x := number(hash(salt, hash(user, []byte(":"), []byte(code))))
	k := number(hash(padded(srpN), padded(srpG)))
	a := number(randomBytes(32))
	public := new(big.Int).Exp(srpG, a, srpN)
	u := number(hash(padded(public), padded(serverPublic)))

	// S = (B - k*g^x) ^ (a + u*x)
	base := new(big.Int).Exp(srpG, x, srpN)
	base.Mod(base.Sub(serverPublic, base.Mul(base, k)), srpN)
	power := new(big.Int).Mul(u, x)
	secret = hash(new(big.Int).Exp(base, power.Add(power, a), srpN).Bytes())

	mixed, g := hash(srpN.Bytes()), hash(srpG.Bytes())
	for i := range mixed {
		mixed[i] ^= g[i]
	}
	proof := hash(mixed, hash(user), salt, public.Bytes(), serverPublic.Bytes(), secret)
	b, err := c.post("/pair-setup",
		tlvEncode(tlv{tlvState, []byte{3}}, tlv{tlvPublicKey, padded(public)}, tlv{tlvProof, proof}), c.pairHeaders())
	if err != nil {
		return nil, err
	}
	reply := tlvDecode(b)
	if err := pairingError(reply); err != nil {
		return nil, err
	}
	theirs, ok := reply[tlvProof]
	if !ok && code != "" {
		// The proof is how the TV shows that it knows the code.
		return nil, fmt.Errorf("%w: it didn't prove that it knows the code", ErrReceiverNotAuthenticated)
	}
	if ok && !bytes.Equal(theirs, hash(public.Bytes(), proof, secret)) {
		return nil, errors.New("the TV's proof is wrong")
	}
	return secret, nil
}

// exchangeKeys swaps the keys that later connections are checked with.
func (c *AirPlayClient) exchangeKeys(secret []byte, known bool) error {
	key := func(name string) []byte {
		return hkdfSHA512(secret, []byte("Pair-Setup-"+name+"-Salt"), []byte("Pair-Setup-"+name+"-Info"), 32)
	}
	sealKey, id := key("Encrypt"), []byte(c.PairingID)
	me := []tlv{
		{tlvIdentifier, id}, {tlvPublicKey, c.PairKeys.Ed25519Public},
		{tlvSignature, ed25519.Sign(c.PairKeys.Ed25519Private, bytes.Join([][]byte{key("Controller-Sign"), id, c.PairKeys.Ed25519Public}, nil))},
	}
	if c.legacyOr(c.pairType) == pairingTypeScreenCapture {
		me = append(me, tlv{tlvACL, []byte(screenCaptureACL)})
	}
	b, err := c.post("/pair-setup",
		tlvEncode(tlv{tlvEncryptedData, seal(sealKey, "PS-Msg05", tlvEncode(me...))}, tlv{tlvState, []byte{5}}), c.pairHeaders())
	if err != nil {
		return err
	}
	reply := tlvDecode(b)
	if err := pairingError(reply); err != nil {
		return err
	}
	c.receiver, c.transientSetup = nil, !known
	if known {
		// Only the TV that showed the code can have made this part, so it
		// settles who the TV is from now on.
		plain, err := open(sealKey, "PS-Msg06", reply[tlvEncryptedData])
		if err != nil {
			return fmt.Errorf("%w: %w", ErrReceiverNotAuthenticated, err)
		}
		them := tlvDecode(plain)
		who := &ReceiverIdentity{ID: string(them[tlvIdentifier]), PublicKey: them[tlvPublicKey]}
		if who.ID == "" {
			return fmt.Errorf("%w: it has no name", ErrReceiverNotAuthenticated)
		}
		signed := bytes.Join([][]byte{key("Accessory-Sign"), them[tlvIdentifier], who.PublicKey}, nil)
		if err := verifyReceiverSignature(who, them[tlvIdentifier], signed, them[tlvSignature]); err != nil {
			return err
		}
		c.receiver = who
	}
	c.PairKeys.SharedSecret = secret
	return nil
}

// PairVerify checks that this is the paired TV, and encrypts the connection.
func (c *AirPlayClient) PairVerify(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.receiver.valid() && !c.transientSetup {
		// Nothing would tell the paired TV from any other device.
		return fmt.Errorf("%w: nothing is known about it", ErrReceiverNotAuthenticated)
	}
	if c.protocol == PairingProtocolRaw {
		return c.rawPairVerify()
	}

	mine, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	public := mine.PublicKey().Bytes()
	head := c.pairHeaders()
	// Older TVs keep FairPlay's key as it is.
	mix := !c.info.SupportsLegacyPairing() || c.info.supportsCoreUtilsPairing()
	if mix {
		head["X-Apple-PD"] = "1"
	}
	b, err := c.post("/pair-verify", tlvEncode(tlv{tlvState, []byte{1}}, tlv{tlvPublicKey, public}), head)
	if err != nil {
		return err
	}
	reply := tlvDecode(b)
	if err := pairingError(reply); err != nil {
		return err
	}
	theirs := reply[tlvPublicKey]
	secret, err := agree(mine, theirs)
	if err != nil {
		return err
	}
	key := hkdfSHA512(secret, []byte("Pair-Verify-Encrypt-Salt"), []byte("Pair-Verify-Encrypt-Info"), 32)

	// The TV has to sign both keys with the one it was paired with. A TV that
	// was paired without a code has no such key.
	known := c.receiver.valid()
	if sealed := reply[tlvEncryptedData]; known || len(sealed) > 0 {
		plain, err := open(key, "PV-Msg02", sealed)
		if err != nil {
			if known {
				err = fmt.Errorf("%w: %w", ErrReceiverNotAuthenticated, err)
			}
			return err
		}
		if known {
			them := tlvDecode(plain)
			signed := bytes.Join([][]byte{theirs, them[tlvIdentifier], public}, nil)
			if err := verifyReceiverSignature(c.receiver, them[tlvIdentifier], signed, them[tlvSignature]); err != nil {
				return err
			}
		}
	}

	id := []byte(c.PairingID)
	proof := tlvEncode(tlv{tlvIdentifier, id},
		tlv{tlvSignature, ed25519.Sign(c.PairKeys.Ed25519Private, bytes.Join([][]byte{public, id, theirs}, nil))})
	b, err = c.post("/pair-verify", tlvEncode(tlv{tlvState, []byte{3}}, tlv{tlvEncryptedData, seal(key, "PV-Msg03", proof)}), head)
	if err != nil {
		return err
	}
	reply = tlvDecode(b)
	if err := pairingError(reply); err != nil {
		return err
	}
	if known && !bytes.Equal(reply[tlvState], []byte{4}) {
		return fmt.Errorf("%w: it didn't finish", ErrReceiverNotAuthenticated)
	}

	c.PairKeys.SharedSecret, c.PairKeys.MixFairPlayKey = secret, mix
	c.use(newSealedConn(c.conn, secret, controlSalt, controlRead, controlWrite))
	c.encrypted, c.protocol = true, PairingProtocolHAP
	return nil
}

func agree(mine *ecdh.PrivateKey, theirs []byte) ([]byte, error) {
	key, err := ecdh.X25519().NewPublicKey(theirs)
	if err != nil {
		return nil, err
	}
	return mine.ECDH(key)
}

// rawPairSetup swaps keys in the oldest way to pair.
func (c *AirPlayClient) rawPairSetup() ([]byte, error) {
	key, err := c.post("/pair-setup", c.PairKeys.Ed25519Public, nil)
	if err == nil && len(key) != ed25519.PublicKeySize {
		err = fmt.Errorf("pairing key of %d bytes", len(key))
	}
	return key, err
}

func (c *AirPlayClient) rawPair(key []byte) error {
	// Pairing again on a new connection must not quietly accept another key.
	if c.receiver.valid() && !bytes.Equal(c.receiver.PublicKey, key) {
		return fmt.Errorf("%w: its key has changed", ErrReceiverNotAuthenticated)
	}
	c.transientSetup, c.receiver = true, &ReceiverIdentity{PublicKey: key}
	return c.rawPairVerify()
}

// rawPairVerify is PairVerify for raw pairing. The connection isn't encrypted
// after it.
func (c *AirPlayClient) rawPairVerify() error {
	// The key to check comes from pairing, and never from the TV's info: any
	// device can write its own key there.
	if !c.receiver.valid() {
		return fmt.Errorf("%w: its key isn't known", ErrReceiverNotAuthenticated)
	}
	mine, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	public := mine.PublicKey().Bytes()
	head := map[string]string{"X-Apple-PD": "1", "X-Apple-ProtocolVersion": "1"}
	reply, err := c.post("/pair-verify", bytes.Join([][]byte{{1, 0, 0, 0}, public, c.PairKeys.Ed25519Public}, nil), head)
	if err != nil {
		return err
	}
	if len(reply) != 32+ed25519.SignatureSize {
		return fmt.Errorf("pairing reply of %d bytes", len(reply))
	}
	theirs, signature := reply[:32], reply[32:]
	secret, err := agree(mine, theirs)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(hash([]byte("Pair-Verify-AES-Key"), secret)[:16])
	if err != nil {
		return err
	}
	stream := cipher.NewCTR(block, hash([]byte("Pair-Verify-AES-IV"), secret)[:16])
	stream.XORKeyStream(signature, signature)
	if err := verifyReceiverSignature(c.receiver, nil, append(bytes.Clone(theirs), public...), signature); err != nil {
		return err
	}
	proof := ed25519.Sign(c.PairKeys.Ed25519Private, append(bytes.Clone(public), theirs...))
	stream.XORKeyStream(proof, proof)
	if _, err := c.post("/pair-verify", append(make([]byte, 4), proof...), head); err != nil {
		return err
	}
	c.PairKeys.SharedSecret, c.PairKeys.MixFairPlayKey = secret, true
	c.pairType, c.protocol = pairingTypeLegacy, PairingProtocolRaw
	return nil
}

type tlv struct {
	tag   byte
	value []byte
}

func tlvEncode(items ...tlv) (b []byte) {
	for _, item := range items {
		for v := item.value; ; {
			n := min(len(v), 255)
			b = append(append(b, item.tag, byte(n)), v[:n]...)
			if v = v[n:]; len(v) == 0 {
				break
			}
		}
	}
	return b
}

func tlvDecode(b []byte) map[byte][]byte {
	items := map[byte][]byte{}
	for len(b) >= 2 && int(b[1]) <= len(b)-2 {
		n := 2 + int(b[1])
		items[b[0]] = append(items[b[0]], b[2:n]...)
		b = b[n:]
	}
	return items
}

// pairingError reads the error in a reply, if there is one.
func pairingError(reply map[byte][]byte) error {
	code, ok := reply[tlvError]
	if !ok {
		return nil
	}
	if len(code) != 1 {
		return fmt.Errorf("%w: its reply is malformed", ErrReceiverNotAuthenticated)
	}
	names := map[byte]string{2: "wrong code", pairingErrorBusy: "busy", 4: "too many devices", 5: "too many tries", 6: "unavailable", 7: "busy"}
	return fmt.Errorf("the TV refused to pair: %s (%d)", cmp.Or(names[code[0]], "unknown error"), code[0])
}

func hkdfSHA512(secret, salt, info []byte, size int) []byte {
	key, err := hkdf.Key(sha512.New, secret, salt, string(info), size)
	if err != nil {
		panic(err) // only for impossible sizes
	}
	return key
}

func seal(key []byte, name string, plain []byte) []byte {
	aead, _ := chacha20poly1305.New(key)
	return aead.Seal(nil, append(make([]byte, 4), name...), plain, nil)
}

func open(key []byte, name string, sealed []byte) ([]byte, error) {
	aead, _ := chacha20poly1305.New(key)
	return aead.Open(nil, append(make([]byte, 4), name...), sealed, nil)
}

func nonceBytes(n uint64) []byte {
	return binary.LittleEndian.AppendUint64(make([]byte, 4, 12), n)
}
