package airplay

import (
	"bufio"
	"context"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"howett.net/plist"
)

const (
	maxSealed    = 1024 // bytes in one encrypted block
	maxEventHead = 16 << 10
	maxEventBody = 1 << 20
)

// sealedConn encrypts a connection in small numbered blocks, as HomeKit does.
type sealedConn struct {
	net.Conn
	in, out       cipher.AEAD
	inNum, outNum uint64
	left          []byte // decrypted bytes not read yet
	mu            sync.Mutex
}

func newSealedConn(conn net.Conn, secret []byte, salt, inKey, outKey string) *sealedConn {
	aead := func(info string) cipher.AEAD {
		a, _ := chacha20poly1305.New(hkdfSHA512(secret, []byte(salt), []byte(info), chacha20poly1305.KeySize))
		return a
	}
	return &sealedConn{Conn: conn, in: aead(inKey), out: aead(outKey)}
}

func (c *sealedConn) Read(p []byte) (int, error) {
	for len(c.left) == 0 {
		var size [2]byte
		if _, err := io.ReadFull(c.Conn, size[:]); err != nil {
			return 0, err
		}
		n := int(binary.LittleEndian.Uint16(size[:]))
		if n < 1 || n > maxSealed {
			return 0, fmt.Errorf("encrypted block of %d bytes", n)
		}
		block := make([]byte, n+c.in.Overhead())
		if _, err := io.ReadFull(c.Conn, block); err != nil {
			return 0, err
		}
		plain, err := c.in.Open(block[:0], nonceBytes(c.inNum), block, size[:])
		if err != nil {
			return 0, err
		}
		c.inNum++
		c.left = plain
	}
	n := copy(p, c.left)
	c.left = c.left[n:]
	return n, nil
}

func (c *sealedConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sealed := make([]byte, 0, len(p)+(len(p)/maxSealed+1)*(2+c.out.Overhead()))
	for rest := p; len(rest) > 0; {
		n := min(len(rest), maxSealed)
		size := binary.LittleEndian.AppendUint16(nil, uint16(n))
		sealed = c.out.Seal(append(sealed, size...), nonceBytes(c.outNum), rest[:n], size)
		c.outNum++
		rest = rest[n:]
	}
	if _, err := c.Conn.Write(sealed); err != nil {
		return 0, err
	}
	return len(p), nil
}

// dialEvents opens the connection the TV sends its commands on. Its keys are
// named from the TV's side.
func (c *AirPlayClient) dialEvents(ctx context.Context, port int, clock *tvClock) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", c.peerPort(port), 3*time.Second)
	if err != nil {
		return nil, err
	}
	if c.encrypted {
		conn = newSealedConn(conn, c.PairKeys.SharedSecret, "Events-Salt",
			"Events-Write-Encryption-Key", "Events-Read-Encryption-Key")
	}
	go func() {
		defer conn.Close()
		if err := serveEvents(conn, clock); err != nil && ctx.Err() == nil {
			log.Print("events: ", err)
		}
	}()
	return conn, nil
}

// serveEvents accepts every command. The only one that matters here names a
// new clock to follow.
func serveEvents(conn net.Conn, clock *tvClock) error {
	limit := &io.LimitedReader{R: conn}
	in := bufio.NewReader(limit)
	for {
		limit.N = maxEventHead
		r := textproto.NewReader(in)
		line, err := r.ReadLine()
		if err != nil {
			return err
		}
		head, err := r.ReadMIMEHeader()
		if err != nil {
			return err
		}
		at := time.Now()
		size := 0
		if s := head.Get("Content-Length"); s != "" {
			if size, err = strconv.Atoi(s); err != nil || size < 0 || size > maxEventBody {
				return fmt.Errorf("event of %q bytes", s)
			}
		}
		if _, err := strconv.ParseUint(head.Get("CSeq"), 10, 64); err != nil {
			return fmt.Errorf("event without a number: %w", err)
		}
		limit.N = int64(size)
		body := make([]byte, size)
		if _, err := io.ReadFull(in, body); err != nil {
			return err
		}
		if clock != nil && strings.HasPrefix(line, "POST /command ") {
			var command struct {
				Type  string `plist:"type"`
				Value dict   `plist:"value"`
			}
			if _, err := plist.Unmarshal(body, &command); err == nil && command.Type == "updateTimingPeerInfo" {
				clock.follow(plistUint(command.Value["ClockID"]), at)
			}
		}
		if _, err := fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n", head.Get("CSeq")); err != nil {
			return err
		}
	}
}
