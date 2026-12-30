package airplay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"howett.net/plist"
)

const (
	userAgent  = "AirPlay/935.7.1"
	plistType  = "application/x-apple-binary-plist"
	binaryType = "application/octet-stream"

	maxHead        = 16 << 10
	maxBody        = 8 << 20
	requestTimeout = 30 * time.Second
)

// AirPlayClient is the control connection to one TV.
type AirPlayClient struct {
	host string
	port int

	mu     sync.Mutex // one request at a time
	conn   net.Conn
	in     wire
	number int64 // of the last request

	info     *ReceiverInfo
	infoData dict   // what info was read from
	server   string // names the TV's software

	PairKeys  *PairKeys
	PairingID string // names this PC to TVs
	pairType  int    // the pairing being tried now
	// protocol is the pairing that worked. A TV can list one it doesn't have,
	// so its features only decide which to try first.
	protocol PairingProtocol
	// receiver is who the TV proved to be when it was paired. Later
	// connections must prove the same.
	receiver *ReceiverIdentity
	// transientSetup is set when this connection was paired without a code.
	// Only then may a TV skip proving who it is.
	transientSetup  bool
	pairedTransient bool
	ntpOnly         bool // the TV's own clock didn't work

	encrypted bool
	lost      bool // a reply is missing, and could still turn up
	sessionID string

	// FairPlay's keys for picture and sound.
	fpKey, fpIV []byte
	fpAesKey    []byte // the key before pairing is mixed in
	FpEkey      []byte // the same key, wrapped for the TV

	password  string
	challenge *digestChallenge // reused, so later requests aren't refused first
}

func NewAirPlayClient(host string, port int) *AirPlayClient {
	return &AirPlayClient{
		host: host, port: port,
		sessionID: generateUUID(), PairingID: generateUUID(),
		pairType: pairingTypeScreenCapture,
	}
}

// SetPassword sets the password for TVs that ask for one with each request.
func (c *AirPlayClient) SetPassword(password string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.password = password
}

func (c *AirPlayClient) Connect(ctx context.Context) error {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(c.host, strconv.Itoa(c.port)))
	if err != nil {
		return err
	}
	c.use(conn)
	return nil
}

func (c *AirPlayClient) use(conn net.Conn) {
	c.conn, c.in, c.lost = conn, newWire(conn), false
}

func (c *AirPlayClient) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// peer is the address this connection reached. Every other connection has to
// use it too: looking the name up again could give another one.
func (c *AirPlayClient) peer() string {
	addr, ok := c.conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return c.host
	}
	return (&net.IPAddr{IP: addr.IP, Zone: addr.Zone}).String()
}

func (c *AirPlayClient) peerPort(port int) string {
	return net.JoinHostPort(c.peer(), strconv.Itoa(port))
}

// reconnect starts over with the TV, because a failed setup leaves nothing on
// the old connection that can be used again.
func (c *AirPlayClient) reconnect(ctx context.Context) error {
	id, transient, fairPlay := c.info.DeviceID, c.pairedTransient, c.fpKey != nil
	_ = c.Close()
	c.encrypted, c.transientSetup, c.challenge = false, false, nil
	c.fpKey, c.fpIV, c.FpEkey, c.fpAesKey = nil, nil, nil, nil
	if err := c.Connect(ctx); err != nil {
		return err
	}
	info, err := c.GetInfo()
	if err != nil {
		return err
	}
	if !strings.EqualFold(id, info.DeviceID) {
		return fmt.Errorf("%w: its ID changed from %q to %q", ErrReceiverNotAuthenticated, id, info.DeviceID)
	}
	if transient {
		err = c.pairTransient(ctx)
	} else {
		err = c.PairVerify(ctx)
	}
	if err == nil && fairPlay {
		err = c.FairPlaySetup(ctx)
	}
	return err
}

// wire reads messages of a limited size.
type wire struct {
	limit *io.LimitedReader
	buf   *bufio.Reader
}

func newWire(r io.Reader) wire {
	limit := &io.LimitedReader{R: r}
	return wire{limit, bufio.NewReader(limit)}
}

// message reads a request or a reply. Header names come back in lower case.
func (w wire) message() (line string, head map[string]string, body []byte, err error) {
	w.limit.N = maxHead
	head = map[string]string{}
	size := 0
	for {
		s, err := w.buf.ReadString('\n')
		if err != nil {
			return line, head, nil, err
		}
		s = strings.TrimRight(s, "\r\n")
		if line == "" {
			line = s
			continue
		}
		if s == "" {
			break
		}
		name, value, _ := strings.Cut(s, ":")
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == "content-length" {
			n, err := strconv.ParseUint(value, 10, 31)
			if last, again := head[name]; err != nil || n > maxBody || again && last != value {
				return line, head, nil, fmt.Errorf("bad Content-Length %q", value)
			}
			size = int(n)
		}
		head[name] = value
	}
	w.limit.N = int64(size)
	body = make([]byte, size)
	_, err = io.ReadFull(w.buf, body)
	return line, head, body, err
}

// HTTPStatusError is a complete reply that said no.
type HTTPStatusError struct {
	StatusCode int
	Body       []byte
}

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d (%q)", e.StatusCode, e.Body) }

// refused reports if err is a complete reply with one of these codes.
func refused(err error, codes ...int) bool {
	var status *HTTPStatusError
	if !errors.As(err, &status) {
		return false
	}
	for _, code := range codes {
		if status.StatusCode == code {
			return true
		}
	}
	return len(codes) == 0
}

// broken reports if a request ended without a complete reply.
func broken(err error) bool { return err != nil && !refused(err) }

// ErrCredentialsRequired means the TV wants a password this client doesn't
// have. The request can be tried again after SetPassword.
var ErrCredentialsRequired = errors.New("the TV needs a password")

// request sends one request and reads the reply.
func (c *AirPlayClient) request(method, uri, contentType string, body []byte, head map[string]string) ([]byte, map[string]string, error) {
	return c.requestWithin(requestTimeout, method, uri, contentType, body, head)
}

func (c *AirPlayClient) requestWithin(timeout time.Duration, method, uri, contentType string, body []byte, head map[string]string) ([]byte, map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	auth := ""
	if c.password != "" && c.challenge != nil {
		auth = c.challenge.answer(c.password, method, uri)
	}
	reply, replyHead, err := c.exchange(timeout, method, uri, contentType, body, head, auth)
	if !refused(err, 401) {
		return reply, replyHead, err
	}
	challenge, ok := parseDigestChallenge(replyHead["www-authenticate"])
	if !ok {
		return nil, replyHead, err
	}
	c.challenge = challenge
	if c.password == "" {
		return nil, replyHead, fmt.Errorf("%w: %w", ErrCredentialsRequired, err)
	}
	reply, replyHead, err = c.exchange(timeout, method, uri, contentType, body, head, challenge.answer(c.password, method, uri))
	if refused(err, 401) {
		log.Print("the TV refused the password")
	}
	return reply, replyHead, err
}

func (c *AirPlayClient) exchange(timeout time.Duration, method, uri, contentType string, body []byte, head map[string]string, auth string) ([]byte, map[string]string, error) {
	c.number++
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: %s\r\n", method, uri, c.number, userAgent)
	for name, value := range head {
		fmt.Fprintf(&b, "%s: %s\r\n", name, value)
	}
	if auth != "" {
		fmt.Fprintf(&b, "Authorization: %s\r\n", auth)
	}
	if contentType != "" && len(body) > 0 {
		fmt.Fprintf(&b, "Content-Type: %s\r\n", contentType)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.Write(body)

	_ = c.conn.SetDeadline(time.Now().Add(timeout))
	defer c.conn.SetDeadline(time.Time{})
	c.lost = true
	if _, err := c.conn.Write(b.Bytes()); err != nil {
		return nil, nil, err
	}
	line, replyHead, reply, err := c.in.message()
	if err != nil {
		return nil, replyHead, fmt.Errorf("read the reply to %s: %w", method, err)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return nil, replyHead, fmt.Errorf("bad reply %q", line)
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return nil, replyHead, fmt.Errorf("bad reply %q", line)
	}
	c.lost = false
	if uri != "/feedback" { // every two seconds
		log.Printf("%s %s: %d", method, uri, code)
	}
	if code < 200 || code >= 300 {
		return nil, replyHead, &HTTPStatusError{code, reply}
	}
	return reply, replyHead, nil
}

// post sends a pairing message.
func (c *AirPlayClient) post(path string, body []byte, head map[string]string) ([]byte, error) {
	reply, _, err := c.request("POST", path, binaryType, body, head)
	return reply, err
}

// GetInfo asks the TV what it can do.
func (c *AirPlayClient) GetInfo() (*ReceiverInfo, error) {
	return c.getInfo(requestTimeout)
}

func (c *AirPlayClient) getInfo(timeout time.Duration) (*ReceiverInfo, error) {
	body, head, err := c.requestWithin(timeout, "GET", "/info", "", nil, nil)
	if err != nil {
		return nil, err
	}
	var data dict
	if _, err := plist.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("the TV's info: %w", err)
	}
	c.infoData = nil
	return c.learn(data, head["server"])
}

// learn adds to what is known about the TV. Setting up a session can reveal
// more, such as the size of its screen.
func (c *AirPlayClient) learn(data dict, server string) (*ReceiverInfo, error) {
	if server != "" {
		c.server = server
	}
	all := dict{}
	maps.Copy(all, c.infoData)
	if data["featuresEx"] != nil {
		delete(all, "features") // the long form replaces both
	}
	maps.Copy(all, data)
	info, err := newReceiverInfo(all, c.server)
	if err != nil {
		return nil, err
	}
	c.info, c.infoData = info, all
	return info, nil
}
