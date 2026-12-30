package airplay

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

type dict = map[string]any

// plistUint reads a whole number. Property lists have several kinds.
func plistUint(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case int64:
		return uint64(n)
	case float64:
		return uint64(n)
	case float32:
		return uint64(n)
	}
	return 0
}

func plistPort(v any) int {
	if n := plistUint(v); n < 1<<16 {
		return int(n)
	}
	return 0
}

// plistData is data, or the same as a hex string.
type plistData []byte

func (d *plistData) UnmarshalPlist(unmarshal func(any) error) error {
	var data []byte
	if unmarshal(&data) == nil {
		*d = data
		return nil
	}
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	data, err := hex.DecodeString(s)
	*d = data
	return err
}

// plistFloat is any kind of number.
type plistFloat float64

func (n *plistFloat) UnmarshalPlist(unmarshal func(any) error) error {
	var i int64
	if unmarshal(&i) == nil {
		*n = plistFloat(i)
		return nil
	}
	return unmarshal((*float64)(n))
}

// formatMask is a set of sound formats. Some TVs send it as a negative number.
type formatMask uint64

func (m *formatMask) UnmarshalPlist(unmarshal func(any) error) error {
	var i int64
	if unmarshal(&i) == nil {
		*m = formatMask(i)
		return nil
	}
	return unmarshal((*uint64)(m))
}

// featureSet is the long form of a TV's list of features, lowest bit first.
type featureSet []byte

func (f featureSet) has(bit uint) bool {
	return bit/8 < uint(len(f)) && f[bit/8]>>(bit%8)&1 != 0
}

func (f featureSet) low() uint64 {
	var b [8]byte
	copy(b[:], f)
	return binary.LittleEndian.Uint64(b[:])
}

func (f *featureSet) UnmarshalPlist(unmarshal func(any) error) (err error) {
	var s string
	if unmarshal(&s) == nil {
		*f, err = parseFeatureSet(s)
		return err
	}
	return unmarshal((*[]byte)(f))
}

func parseFeatureSet(s string) (featureSet, error) {
	b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
	if err != nil {
		return nil, fmt.Errorf("extended features: %w", err)
	}
	return b, nil
}
