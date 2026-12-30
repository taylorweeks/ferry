package airplay

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"
)

// digestUser is the name TVs expect. They don't say so, and a wrong name looks
// just like a wrong password.
const digestUser = "AirPlay"

// digestChallenge is a TV's request for a password.
type digestChallenge struct{ realm, nonce string }

func parseDigestChallenge(value string) (*digestChallenge, bool) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(value), " ")
	if !strings.EqualFold(scheme, "Digest") {
		return nil, false
	}
	params := parseAuthParams(rest)
	realm, hasRealm := params["realm"]
	nonce, hasNonce := params["nonce"]
	return &digestChallenge{realm, nonce}, hasRealm && hasNonce
}

// parseAuthParams splits a comma-separated list of key="value" (or bare
// key=value) auth parameters. Quoted values are unquoted, and a comma inside
// quotes is kept rather than treated as a separator -- nonces are base64 and
// can contain characters that would otherwise confuse a naive split.
func parseAuthParams(s string) map[string]string {
	params := make(map[string]string)

	var key, val strings.Builder
	inKey, inQuotes := true, false

	flush := func() {
		k := strings.ToLower(strings.TrimSpace(key.String()))
		if k != "" {
			params[k] = strings.TrimSpace(val.String())
		}
		key.Reset()
		val.Reset()
		inKey = true
	}

	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case inQuotes && ch == '"':
			inQuotes = false
		case inQuotes:
			val.WriteByte(ch)
		case ch == '"' && !inKey:
			inQuotes = true
		case ch == '=' && inKey:
			inKey = false
		case ch == ',':
			flush()
		case inKey:
			key.WriteByte(ch)
		default:
			val.WriteByte(ch)
		}
	}
	flush()

	return params
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s)) // what the protocol uses
	return hex.EncodeToString(sum[:])
}

// answer returns the Authorization header for one request (RFC 2069).
func (c *digestChallenge) answer(password, method, uri string) string {
	who := md5Hex(digestUser + ":" + c.realm + ":" + password)
	what := md5Hex(method + ":" + uri)
	return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
		digestUser, c.realm, c.nonce, uri, md5Hex(who+":"+c.nonce+":"+what))
}
