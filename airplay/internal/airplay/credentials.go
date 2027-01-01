package airplay

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ferry/keep"
)

// SavedCredentials is one saved pairing.
type SavedCredentials struct {
	PairingID       string          `json:"pairing_id"`
	Ed25519Public   []byte          `json:"ed25519_public"`
	Ed25519Seed     []byte          `json:"ed25519_seed"` // 32-byte seed (private key is derived from this)
	PairingProtocol PairingProtocol `json:"pairing_protocol,omitempty"`
	// ReceiverID and ReceiverPublicKey are the RECEIVER's long-term identity,
	// proven during pair-setup: its HAP pairing identifier (empty for raw
	// pairings) and Ed25519 public key. Every later pair-verify checks the
	// receiver's signature against them. Credentials saved before they were
	// recorded cannot tell the paired receiver from an impersonator, and are
	// not used to verify -- the receiver is paired with again instead.
	ReceiverID        string `json:"receiver_id,omitempty"`
	ReceiverPublicKey []byte `json:"receiver_ed25519_public,omitempty"`
}

// HasPairingCredentials reports whether the saved entry contains a usable
// AirPlay pairing identity.
func (c *SavedCredentials) HasPairingCredentials() bool {
	return c != nil && c.PairingID != "" &&
		len(c.Ed25519Public) == ed25519.PublicKeySize &&
		len(c.Ed25519Seed) == ed25519.SeedSize
}

// HasReceiverIdentity reports whether the saved entry records the receiver's
// own identity, which pair-verify needs to authenticate it.
func (c *SavedCredentials) HasReceiverIdentity() bool {
	if c == nil || len(c.ReceiverPublicKey) != ed25519.PublicKeySize {
		return false
	}
	// A HAP pairing names its receiver; a raw one has no identifier to name.
	return c.ReceiverID != "" || c.PairingProtocol == PairingProtocolRaw
}

// UsesRawPairing reports whether the saved pairing is a raw AirPlay pairing.
// Raw pair-setup takes no code and authenticates nobody; the only identity
// such a pairing can hold is the key the receiver gave the first time.
//
// Only the entry itself can say so. Entries older than PairingProtocol name no
// protocol; RestorePairingCredentials guesses theirs from /info, but /info is
// written by whatever answers at the address, and treating such an entry as
// raw would let that device choose to be paired with without a code. They
// count as code-paired.
func (c *SavedCredentials) UsesRawPairing() bool {
	return c != nil && c.PairingProtocol == PairingProtocolRaw
}

// RestorePairingCredentials gets ready for PairVerify. If the receiver's
// identity wasn't saved, PairVerify refuses, and the caller pairs again.
func (c *AirPlayClient) RestorePairingCredentials(saved *SavedCredentials) error {
	if !saved.HasPairingCredentials() {
		return errors.New("the saved pairing is incomplete")
	}
	if saved.PairingProtocol != PairingProtocolHAP && saved.PairingProtocol != PairingProtocolRaw {
		return fmt.Errorf("unknown pairing protocol %q", saved.PairingProtocol)
	}
	c.protocol, c.PairingID = saved.PairingProtocol, saved.PairingID
	c.PairKeys = &PairKeys{
		Ed25519Public:  saved.Ed25519Public,
		Ed25519Private: ed25519.NewKeyFromSeed(saved.Ed25519Seed),
	}
	c.receiver, c.transientSetup, c.pairedTransient = nil, false, false
	if saved.HasReceiverIdentity() {
		c.receiver = &ReceiverIdentity{ID: saved.ReceiverID, PublicKey: saved.ReceiverPublicKey}
	}
	return nil
}

// CredentialStore keeps pairings in a JSON file.
type CredentialStore struct {
	path    string
	devices map[string]*SavedCredentials
}

func NewCredentialStore(path string) (*CredentialStore, error) {
	cs := &CredentialStore{path: path, devices: map[string]*SavedCredentials{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cs, nil
	}
	if err != nil {
		return nil, err
	}
	return cs, json.Unmarshal(data, &cs.devices)
}

// LookupReceiver finds the saved pairing for a receiver, given the device ID
// the caller means (expectedID, from discovery or configuration; may be empty)
// and the one the device at the address reports in /info (reportedID).
//
// The reported ID alone cannot be trusted: the device writes it itself. An
// impersonator that names itself as a receiver never seen before has no saved
// pairing to fail, and would be paired with from scratch -- transiently, if it
// also claims to need no code. So when the caller knows which receiver it
// means, that receiver's pairing is the one that applies, and a device naming
// itself differently is refused while that pairing exists.
//
// A store that cannot be read is an error, not "never paired": treating a
// locked keyring as a first contact would pair from scratch with whatever
// answers.
func (cs *CredentialStore) LookupReceiver(expectedID, reportedID string) (*SavedCredentials, error) {
	expected, reported := cs.devices[expectedID], cs.devices[reportedID]
	if expectedID == "" || strings.EqualFold(expectedID, reportedID) {
		if reported == nil {
			return expected, nil
		}
		return reported, nil
	}
	if expected.HasPairingCredentials() {
		return nil, fmt.Errorf("%w: it names itself %q, not %q", ErrReceiverNotAuthenticated, reportedID, expectedID)
	}
	// Not paired with the TV that was meant, so this is a first contact either
	// way. Its pairing is saved under its own ID.
	return reported, nil
}

// SavePairing stores the pairing c just made. One without a code proves
// nothing about who the TV is, so there is nothing to save.
func (cs *CredentialStore) SavePairing(c *AirPlayClient) error {
	who, keys := c.receiver, c.PairKeys
	if keys == nil || who == nil {
		return nil
	}
	if !who.valid() || c.protocol == PairingProtocolHAP && who.ID == "" {
		return errors.New("the receiver's identity isn't known")
	}
	cs.devices[c.info.DeviceID] = &SavedCredentials{
		PairingID: c.PairingID, Ed25519Public: keys.Ed25519Public, Ed25519Seed: keys.Ed25519Private.Seed(),
		PairingProtocol: c.protocol, ReceiverID: who.ID, ReceiverPublicKey: who.PublicKey,
	}
	data, err := json.MarshalIndent(cs.devices, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cs.path), 0o700); err != nil {
		return err
	}
	return keep.File(cs.path, data)
}
