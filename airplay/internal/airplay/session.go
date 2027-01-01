package airplay

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"howett.net/plist"
)

const (
	sourceVersion = "980.71.1"

	streamAudio = 96
	streamVideo = 110

	infoTimeout     = 3 * time.Second
	volumeTimeout   = 3 * time.Second
	clockTimeout    = 2 * time.Second
	teardownTimeout = 2 * time.Second
	feedbackTimeout = 10 * time.Second
	feedbackEvery   = 2 * time.Second
)

// MirrorSession is a TV that is ready for pictures and sound.
type MirrorSession struct {
	client  *AirPlayClient
	uri     string
	cancel  context.CancelFunc
	workers sync.WaitGroup
	closed  sync.Once

	failOnce sync.Once
	failed   chan struct{} // closed when the connection is lost, after failure is set
	failure  error

	clock *tvClock // nil if the TV follows this PC's clock instead
	lead  pictureLead

	dataMu       sync.Mutex
	dataConn     net.Conn
	sealer       cipher.AEAD   // newer TVs
	sealed       uint64        // pictures encrypted so far
	cipher       cipher.Stream // older TVs
	lastStamp    uint64
	firstPicture chan struct{} // closed once a picture is on its way

	level levels

	events net.Conn
	ports  []net.PacketConn // time, sound control and sound
	audio  *audioStream
}

// mirrorSetup is a session while the TV is still being asked for it.
type mirrorSetup struct {
	*MirrorSession
	c         *AirPlayClient
	ctx       context.Context
	started   bool // the TV has set something up
	record    bool // the TV still has to be told to start
	probed    bool
	eventPort int
	recorded  map[string]string
}

// SetupMirror gets the TV ready. It calls prepare with the picture size once
// that is known. Without sound, the TV's volume is left alone.
func (c *AirPlayClient) SetupMirror(ctx context.Context, sound bool, prepare func(w, h, fps int) error) (*MirrorSession, error) {
	if sound && !c.info.takesALAC() {
		log.Print("this TV only takes a sound format Ferry doesn't have; sending the picture alone")
		sound = false
	}
	ptp := c.encrypted && c.info.has(featurePTP) && c.info.atLeast(354, 54, 6)
	if ptp && !c.ntpOnly {
		s, err := c.setupMirror(ctx, sound, true, prepare)
		if !errors.Is(err, errNoClock) || ctx.Err() != nil {
			return s, err
		}
		log.Printf("%v; using this PC's clock instead", err)
		c.ntpOnly = true
		if err := c.reconnect(ctx); err != nil {
			return nil, err
		}
	}
	return c.setupMirror(ctx, sound, false, prepare)
}

func (c *AirPlayClient) setupMirror(ctx context.Context, sound, ptp bool, prepare func(w, h, fps int) error) (_ *MirrorSession, err error) {
	local := c.conn.LocalAddr().(*net.TCPAddr).IP
	audioHold, videoHold, trip := audioLead, videoLead, pictureTrip
	if onWiFi(local) {
		audioHold, videoHold, trip = audioLeadWiFi, videoLeadWiFi, pictureTripWiFi
	}
	network := "udp"
	if local.To4() != nil {
		network = "udp4" // or Windows won't give the sound priority
	}
	ports, err := consecutivePorts(network, 3)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	host, _, _ := strings.Cut(c.host, "%") // the zone only means something here
	base := "rtsp://" + net.JoinHostPort(host, strconv.Itoa(c.port)) + "/"
	audioID, videoID := streamID(), streamID()
	s := &mirrorSetup{
		MirrorSession: &MirrorSession{
			client: c, uri: base + strconv.FormatInt(audioID, 10), cancel: cancel, lead: pictureLead{now: videoHold, trip: trip},
			failed: make(chan struct{}), firstPicture: make(chan struct{}), ports: ports,
		},
		c: c, ctx: ctx, record: true,
	}
	defer func() {
		if err == nil {
			return
		}
		if c.lost {
			_ = c.Close()
		} else if s.started {
			if _, _, err := c.requestWithin(teardownTimeout, "TEARDOWN", s.uri, "", nil, nil); err != nil {
				_ = c.Close()
			}
		}
		cancel()
		s.closePorts()
		if s.dataConn != nil {
			s.dataConn.Close()
		}
		if s.events != nil {
			s.events.Close()
		}
	}()

	modern := c.encrypted && c.info.supportsCoreUtilsPairing() // each stream gets its own key
	key, iv := c.fpKey, c.fpIV
	if key == nil {
		key, iv = c.plainKeys()
	}
	addFairPlay := func(request dict) {
		if !modern && len(c.FpEkey) > 0 && len(c.fpIV) > 0 {
			request["ekey"], request["eiv"], request["et"] = c.FpEkey, c.fpIV, 32
		}
	}

	device, sessionID := uuidToMAC(c.sessionID), generateUUID()
	about := dict{
		"deviceID": device, "macAddress": device, "sessionUUID": sessionID,
		"sourceVersion": sourceVersion, "isScreenMirroringSession": true,
		"osBuildVersion": "13F69", "model": "Linux", "name": pairingClientName(),
	}
	if ptp {
		s.clock = newTVClock()
		me := dict{
			"ID": generateUUID(), "SupportsClockPortMatchingOverride": true,
			"DeviceType": 0, "Addresses": []any{local.String()},
		}
		about["timingProtocol"], about["timingPeerInfo"], about["timingPeerList"] = "PTP", me, []any{me}
	} else {
		about["timingProtocol"], about["timingPort"] = "NTP", portOf(ports[0])
		go answerNTP(ports[0])
	}
	s.recorded = map[string]string{"Session": sessionID, "Range": "npt=0-", "RTP-Info": "seq=0;rtptime=0"}

	// Newer TVs set up the session first, so that they can say more about their
	// screen. Older ones refuse, and want the sound stream straight away.
	first := maps.Clone(about)
	first["updateSessionRequest"], first["combinedGetInfoWithControlSetup"] = false, true
	addFairPlay(first)
	slow := time.AfterFunc(3*time.Second, func() {
		log.Print("the TV hasn't answered for 3 seconds; a firewall may be stopping it")
	})
	reply, head, at, err := s.setup(s.uri, first)
	slow.Stop()
	sessionFirst := err == nil
	if err != nil && !refused(err, 400, 405, 406, 415, 455, 501) {
		return nil, err
	}
	if sessionFirst {
		if err := s.begin(reply, head, at, prepare); err != nil {
			return nil, err
		}
		if sound && (!c.encrypted || modern) {
			if err := s.start(); err != nil && !refused(err, 455) { // 455: not yet
				return nil, err
			}
		}
	}

	// Sound comes next, even if none will be sent: TVs expect the stream.
	var chachaKey []byte
	if modern {
		chachaKey = randomBytes(chacha20poly1305.KeySize)
	}
	connections := c.info.has(featureConnections)
	reports := sound && connections && c.encrypted && c.info.has(featureSoundReports) && c.info.atLeast(450, 1, 0)
	seed := binary.BigEndian.Uint64(randomBytes(8))
	kind, samples, format := alacType, frameSize, soundALAC
	if !c.info.takesALAC() { // none will be sent, but the TV checks
		kind, samples, format = 8, 480, soundAACELD
	}
	audioRequest := func() dict {
		stream := dict{
			"type": streamAudio, "streamConnectionID": audioID, "ct": kind, "spf": samples,
			"sr": sampleRate, "audioFormat": format, "audioMode": "default", "usingScreen": true,
			"latencyMin": 0, "latencyMax": int(leadSamples(audioHold)), "redundantAudio": redundantCount,
		}
		if chachaKey != nil {
			stream["shk"] = chachaKey
		}
		if connections {
			list := dict{
				"streamConnectionTypeRTP":  dict{"streamConnectionKeyUseStreamEncryptionKey": chachaKey != nil},
				"streamConnectionTypeRTCP": dict{"streamConnectionKeyPort": portOf(ports[1])},
			}
			if reports {
				list["streamConnectionTypeMediaDataControl"] = dict{"streamConnectionKeyEncryptionSeed": int64(seed)}
			}
			stream["isMedia"], stream["supportsDynamicStreamID"], stream["streamConnections"] = false, true, list
		} else {
			stream["controlPort"] = portOf(ports[1])
		}
		request := dict{}
		if !sessionFirst {
			request = maps.Clone(about)
			addFairPlay(request)
		}
		request["streams"] = []any{stream}
		return request
	}
	wrongShape := func(err error) bool { return refused(err, 400, 406, 415, 455, 501) }
	reply, head, at, err = s.setup(s.uri, audioRequest())
	if wrongShape(err) {
		connections = !connections
		reports = reports && connections
		reply, head, at, err = s.setup(s.uri, audioRequest())
	}
	if ptp && !sessionFirst && wrongShape(err) {
		return nil, fmt.Errorf("%w: %w", errNoClock, err)
	}
	if err != nil {
		return nil, err
	}
	if sessionFirst {
		err = s.noted(reply)
	} else {
		err = s.begin(reply, head, at, prepare)
	}
	if err != nil {
		return nil, err
	}
	audio := streamReply(reply, streamAudio)

	video := dict{
		"type": streamVideo, "streamConnectionID": videoID, "latencyMs": videoHold.Milliseconds(), "shiv": iv,
		"timestampInfo": []any{dict{"name": "SubSu"}, dict{"name": "BePxT"}, dict{"name": "AfPxT"}, dict{"name": "BefEn"}, dict{"name": "EmEnc"}},
	}
	if c.encrypted || c.fpKey == nil {
		video["shk"] = key // never over a plain connection if FairPlay carries it
	}
	reply, _, _, err = s.setup(base+strconv.FormatInt(videoID, 10), dict{"streams": []any{video}})
	if err != nil {
		return nil, err
	}
	if err := s.noted(reply); err != nil {
		return nil, err
	}
	port := plistPort(streamReply(reply, streamVideo)["dataPort"])
	if port == 0 {
		return nil, errors.New("the TV gave no port for the picture")
	}
	if s.dataConn, err = net.DialTimeout("tcp", c.peerPort(port), 5*time.Second); err != nil {
		return nil, err
	}
	_ = s.dataConn.(*net.TCPConn).SetWriteBuffer(128 << 10) // pictures wait here, so keep it short
	prefer(s.dataConn.(*net.TCPConn), nil)
	if err := s.secureVideo(modern, key, videoID); err != nil {
		return nil, err
	}

	volume, tell := math.NaN(), false
	if sound {
		if c.info.volumeKnown {
			volume = float64(c.info.Volume)
		} else if c.info.has(featureVolume) || c.info.atLeast(120, 2, 0) {
			body, _, err := c.requestWithin(volumeTimeout, "GET_PARAMETER", s.uri, "text/parameters", []byte("volume\r\n"), nil)
			if broken(err) {
				return nil, err
			}
			volume = parseVolume(body)
		}
		volume, tell = c.info.startVolume(volume)
		s.level.start(volume)
	}
	if err := s.start(); err != nil {
		return nil, err
	}
	if tell {
		_, _, err := c.request("SET_PARAMETER", s.uri, "text/parameters", fmt.Appendf(nil, "volume: %.6f\r\n", volume), nil)
		if broken(err) {
			return nil, err
		}
	}

	dataPort, controlPort, reportPort := audioPorts(audio)
	if sound && dataPort > 0 {
		s.audio, err = newAudioStream(c.peer(), dataPort, controlPort, ports[2], ports[1])
		if err != nil {
			return nil, err
		}
		prefer(ports[2].(*net.UDPConn), s.audio.dataTo)
		if err := s.audio.secure(c.fpKey, c.fpIV, chachaKey); err != nil {
			return nil, err
		}
		s.audio.redundant = c.info.has(featureRedundantSound)
		s.audio.latency = newLatency(audioHold, reports && reportPort > 0)
		if reports && reportPort > 0 {
			if conn, err := c.dialReports(reportPort, seed); err != nil {
				log.Print("sound reports: ", err)
			} else {
				s.workers.Go(func() { _ = s.audio.latency.readReports(ctx, conn) })
			}
		}
	}

	go func() {
		_, err := io.Copy(io.Discard, s.dataConn)
		s.fail(fmt.Errorf("the TV closed the picture: %w", cmp.Or(err, io.EOF)))
	}()
	s.workers.Go(func() { s.heartbeat(ctx) })
	s.workers.Go(func() { s.feedback(ctx) })
	return s.MirrorSession, nil
}

// setup sends one SETUP request.
func (s *mirrorSetup) setup(uri string, request dict) (reply dict, head map[string]string, at time.Time, err error) {
	body, err := plist.Marshal(request, plist.BinaryFormat)
	if err != nil {
		return nil, nil, at, err
	}
	body, head, err = s.c.request("SETUP", uri, plistType, body, nil)
	at = time.Now()
	if err != nil {
		return nil, head, at, fmt.Errorf("SETUP: %w", err)
	}
	s.started = true
	_, err = plist.Unmarshal(body, &reply)
	return reply, head, at, err
}

// noted follows up on what a reply to SETUP can hold.
func (s *mirrorSetup) noted(reply dict) (err error) {
	if port := plistPort(reply["timingPort"]); port > 0 && s.clock == nil && !s.probed {
		s.probed = true
		go probeNTP(s.ctx, s.ports[0], s.c.peerPort(port))
	}
	if port := plistPort(reply["eventPort"]); port > 0 && port != s.eventPort && s.events == nil {
		s.eventPort = port
		if s.events, err = s.c.dialEvents(s.ctx, port, s.clock); err != nil {
			return fmt.Errorf("events: %w", err)
		}
	}
	return nil
}

// begin handles the reply that created the session.
func (s *mirrorSetup) begin(reply dict, head map[string]string, at time.Time, prepare func(w, h, fps int) error) error {
	skip, _ := reply["skipRecord"].(bool)
	s.record = !skip
	screenKnown := false
	if info, ok := reply["info"].(dict); ok {
		if learned, err := s.c.learn(info, head["server"]); err == nil {
			w, _ := learned.screen()
			screenKnown = info["displays"] != nil && w > 0
		}
	}
	if err := s.noted(reply); err != nil {
		return err
	}
	if s.clock != nil {
		peer, _ := reply["timingPeerInfo"].(dict)
		err := s.clock.start(plistUint(peer["ClockID"]), head, at)
		if later, _ := reply["asyncPTPClockConfig"].(bool); err != nil && later && s.events != nil {
			select { // the TV names its clock in an event
			case <-s.clock.ready:
				err = nil
			case <-time.After(clockTimeout):
			case <-s.ctx.Done():
				err = s.ctx.Err()
			}
		}
		if err != nil {
			return err
		}
	}
	if !screenKnown {
		_, err := s.c.getInfo(infoTimeout)
		if errors.Is(err, ErrCredentialsRequired) {
			return fmt.Errorf("the TV asked for a password too late: %v", err)
		}
		if broken(err) {
			return err
		}
	}
	w, h := s.c.info.videoSize()
	return prepare(w, h, s.c.info.pictureRate())
}

// start tells the TV to begin, once.
func (s *mirrorSetup) start() error {
	if !s.record {
		return nil
	}
	if _, _, err := s.c.request("RECORD", s.uri, "", nil, s.recorded); err != nil {
		return fmt.Errorf("RECORD: %w", err)
	}
	s.record = false
	return nil
}

// plainKeys are for TVs without FairPlay.
func (c *AirPlayClient) plainKeys() (key, iv []byte) {
	if !c.encrypted {
		return randomBytes(16), randomBytes(16)
	}
	derive := func(info string) []byte {
		return hkdfSHA512(c.PairKeys.SharedSecret, []byte(controlSalt), []byte(info), 32)[:16]
	}
	return derive(controlWrite), derive(controlRead)
}

func (s *mirrorSetup) secureVideo(modern bool, key []byte, id int64) error {
	secret := s.c.fpAesKey
	if s.c.PairKeys != nil && len(s.c.PairKeys.SharedSecret) > 0 {
		secret = s.c.PairKeys.SharedSecret
	}
	if modern && secret != nil {
		var err error
		s.sealer, err = chacha20poly1305.New(hkdfSHA512(secret, fmt.Appendf(nil, "DataStream-Salt%d", id),
			[]byte("DataStream-Output-Encryption-Key"), chacha20poly1305.KeySize))
		return err
	}
	derive := func(name string) []byte {
		sum := sha512.Sum512(append(fmt.Appendf(nil, "%s%d", name, id), key...))
		return sum[:16]
	}
	block, err := aes.NewCipher(derive("AirPlayStreamKey"))
	if err != nil {
		return err
	}
	s.cipher = cipher.NewCTR(block, derive("AirPlayStreamIV"))
	return nil
}

// streamReply finds one stream in a reply to SETUP.
func streamReply(reply dict, kind uint64) dict {
	streams, _ := reply["streams"].([]any)
	for _, v := range streams {
		if stream, ok := v.(dict); ok && plistUint(stream["type"]) == kind {
			return stream
		}
	}
	return nil
}

func audioPorts(stream dict) (data, control, reports int) {
	list, _ := stream["streamConnections"].(dict)
	port := func(kind string, old any) int {
		entry, _ := list["streamConnectionType"+kind].(dict)
		if n := plistPort(entry["streamConnectionKeyPort"]); n > 0 {
			return n
		}
		return plistPort(old)
	}
	return port("RTP", stream["dataPort"]), port("RTCP", stream["controlPort"]), port("MediaDataControl", nil)
}

func parseVolume(body []byte) float64 {
	for line := range strings.SplitSeq(string(body), "\n") {
		name, value, _ := strings.Cut(line, ":")
		if strings.EqualFold(strings.TrimSpace(name), "volume") {
			if db, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && !math.IsInf(db, 0) {
				return db
			}
		}
	}
	return math.NaN()
}

func (s *MirrorSession) fail(err error) {
	s.failOnce.Do(func() {
		s.failure = err
		close(s.failed)
	})
}

// feedback tells the TV this PC is still there, and corrects its clock.
func (s *MirrorSession) feedback(ctx context.Context) {
	tick := time.NewTicker(feedbackEvery)
	defer tick.Stop()
	for {
		_, head, err := s.client.requestWithin(feedbackTimeout, "POST", "/feedback", "", nil, nil)
		if err == nil && s.clock != nil {
			s.clock.adjust(head, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// HasAudio reports if the TV is ready for sound.
func (s *MirrorSession) HasAudio() bool { return s.audio != nil }

func (s *MirrorSession) Close() {
	s.closed.Do(func() {
		s.cancel()
		select {
		case <-s.failed: // don't wait for a TV that has gone
			_ = s.client.Close()
		default:
		}
		s.workers.Wait()
		_, _, _ = s.client.requestWithin(teardownTimeout, "TEARDOWN", s.uri, "", nil, nil)
		if s.events != nil {
			_ = s.events.Close()
		}
		s.closePorts()
		_ = s.dataConn.Close()
	})
}

func (s *MirrorSession) closePorts() {
	for _, port := range s.ports {
		_ = port.Close()
	}
}

func portOf(conn net.PacketConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

// consecutivePorts opens UDP ports that follow each other, as TVs expect.
func consecutivePorts(network string, count int) ([]net.PacketConn, error) {
	var err error
	for range 20 {
		var ports []net.PacketConn
		next := 0
		for len(ports) < count {
			var port net.PacketConn
			if port, err = net.ListenPacket(network, fmt.Sprintf(":%d", next)); err != nil {
				break
			}
			ports = append(ports, port)
			next = portOf(port) + 1
		}
		if err == nil {
			return ports, nil
		}
		for _, port := range ports {
			port.Close()
		}
	}
	return nil, fmt.Errorf("no free network ports: %w", err)
}

func streamID() int64 { return int64(binary.BigEndian.Uint64(randomBytes(8)) >> 1) }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails
	return b
}

func generateUUID() string {
	b := randomBytes(16)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// uuidToMAC makes a network address that no real card has.
func uuidToMAC(id string) string {
	h := strings.ToUpper(strings.ReplaceAll(id, "-", ""))
	return fmt.Sprintf("02:%s:%s:%s:%s:%s", h[2:4], h[4:6], h[6:8], h[8:10], h[10:12])
}

func putFloat32(b []byte, f float32) { binary.LittleEndian.PutUint32(b, math.Float32bits(f)) }
