package airplay

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
)

var ErrFairPlayUnsupported = errors.New("receiver does not support FairPlay SAP")

// The in-tree FPSAP implementation implements the encryption type used by
// Apple's current screen-mirroring path. Do not guess another selector after a
// receiver rejection: different selectors require different SAP/key handling.
const fairPlayEncryptionType = "32"

// FairPlaySetup agrees on the key for picture and sound.
func (c *AirPlayClient) FairPlaySetup(ctx context.Context) error {
	if !c.info.SupportsFairPlaySAP() {
		return ErrFairPlayUnsupported
	}
	session, err := newFPSAPSession(rand.Reader)
	if err != nil {
		return err
	}
	post := func(message []byte) ([]byte, error) {
		reply, err := c.post("/fp-setup", message, map[string]string{"X-Apple-ET": fairPlayEncryptionType})
		if refused(err, 404) {
			err = ErrFairPlayUnsupported
		}
		return reply, err
	}
	reply, err := post(session.message1())
	if err != nil {
		return err
	}
	proof, err := session.exchangeM3(reply)
	if err != nil {
		return err
	}
	if reply, err = post(proof); err != nil {
		return err
	}
	if err := session.confirmM4(reply); err != nil {
		return err
	}
	key := [16]byte(randomBytes(16))
	wrapped, err := session.wrapKey(key, rand.Reader)
	if err != nil {
		return err
	}
	c.fpAesKey, c.fpKey, c.fpIV, c.FpEkey = key[:], key[:], randomBytes(16), wrapped[:]
	// Pairing can ask for its own secret to be mixed in. That depends on what
	// was agreed then, not on the kind of TV.
	if k := c.PairKeys; k != nil && k.MixFairPlayKey && len(k.SharedSecret) > 0 {
		sum := sha512.Sum512(append(key[:], k.SharedSecret...))
		c.fpKey = sum[:16]
	}
	return nil
}
