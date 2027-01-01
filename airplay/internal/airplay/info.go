package airplay

import (
	"encoding/hex"
	"math"
	"strconv"
	"strings"

	"howett.net/plist"
)

// Numbers of the features Ferry looks at.
const (
	featureScreen           = 7
	featureFairPlay         = 14
	featurePCM              = 18
	featureALAC             = 19
	featureAAC              = 20
	featureAACELD           = 21
	featureThirdParty       = 26
	featureLegacyPairing    = 27
	featureFullHD           = 28 // for TVs that don't list their screen
	featureVolume           = 32
	featurePTP              = 41
	featureSystemPairing    = 43
	featureTransientPairing = 48
	featureThirdPartyTV     = 49
	featureThirdParty2      = 51
	featureUnifiedMedia     = 38
	featureCoreUtilsPairing = 46
	featureConnections      = 59 // one list of connections for each stream
	featureSoundReports     = 60
	featureRedundantSound   = 61

	needsPassword = 1 << 7
	needsPIN      = 1 << 9

	soundPCM    = 1 << 11
	soundALAC   = 1 << 18
	soundAAC    = 1 << 22
	soundAACELD = 1 << 24
)

// ReceiverInfo is what a TV says about itself.
type ReceiverInfo struct {
	Name          string     `plist:"name"`
	Model         string     `plist:"model"`
	Manufacturer  string     `plist:"manufacturer"`
	DeviceID      string     `plist:"deviceID"`
	SourceVersion string     `plist:"sourceVersion"`
	Features      uint64     `plist:"features"`
	FeaturesEx    featureSet `plist:"featuresEx"`
	StatusFlags   uint64     `plist:"statusFlags"`
	PK            plistData  `plist:"pk"`
	Advert        []byte     `plist:"txtAirPlay"`
	Formats       struct {
		Screen formatMask `plist:"screenStream"`
	} `plist:"supportedFormats"`
	Volume   plistFloat `plist:"initialVolume"`
	Muted    bool       `plist:"isMuted"`
	Displays []struct {
		Width     plistFloat `plist:"width"`
		Height    plistFloat `plist:"height"`
		Pixels    plistFloat `plist:"widthPixels"`
		Lines     plistFloat `plist:"heightPixels"`
		MaxPixels plistFloat `plist:"widthPixelsMax"`
		MaxLines  plistFloat `plist:"heightPixelsMax"`
		MaxRate   plistFloat `plist:"maxFPS"`
	} `plist:"displays"`

	volumeKnown bool
}

func newReceiverInfo(data dict, server string) (*ReceiverInfo, error) {
	body, err := plist.Marshal(data, plist.BinaryFormat)
	if err != nil {
		return nil, err
	}
	var i ReceiverInfo
	if _, err := plist.Unmarshal(body, &i); err != nil {
		return nil, err
	}
	has := func(key string) bool { _, ok := data[key]; return ok }

	// The TV's network advert fills in what its info leaves out.
	advert := parseTXT(txtRecords(i.Advert))
	for _, f := range []struct {
		key, txt string
		to       *string
	}{
		{"name", "name", &i.Name}, {"model", "model", &i.Model},
		{"deviceID", "deviceid", &i.DeviceID}, {"sourceVersion", "srcvers", &i.SourceVersion},
	} {
		if !has(f.key) {
			*f.to = advert[f.txt]
		}
	}
	if !has("statusFlags") {
		i.StatusFlags, _ = strconv.ParseUint(advert["flags"], 0, 64)
	}
	if !has("pk") {
		i.PK, _ = hex.DecodeString(strings.TrimSpace(advert["pk"]))
	}
	longForm := has("featuresEx")
	if !longForm {
		i.FeaturesEx, _ = parseFeatureSet(advert["fex"])
	}
	if !has("features") {
		i.Features = parseFeatures(advert["features"])
		if longForm || i.Features == 0 {
			i.Features = i.FeaturesEx.low()
		}
	}
	if name, version, _ := strings.Cut(server, "/"); i.SourceVersion == "" && strings.EqualFold(strings.TrimSpace(name), "AirTunes") {
		i.SourceVersion = strings.TrimSpace(version)
	}
	if !has("supportedFormats") {
		for bit, format := range map[uint]formatMask{
			featurePCM: soundPCM, featureALAC: soundALAC, featureAAC: soundAAC, featureAACELD: soundAACELD,
		} {
			if i.has(bit) {
				i.Formats.Screen |= format
			}
		}
	}
	i.volumeKnown = has("initialVolume")
	return &i, nil
}

func (i *ReceiverInfo) has(bit uint) bool {
	if bit < 64 {
		return i.Features>>bit&1 != 0
	}
	return i.FeaturesEx.has(bit)
}

func (i *ReceiverInfo) hasAny(bits ...uint) bool {
	for _, bit := range bits {
		if i.has(bit) {
			return true
		}
	}
	return false
}

// atLeast reports if the TV's AirPlay version is this one or newer.
func (i *ReceiverInfo) atLeast(version ...int) bool {
	parts := strings.Split(i.SourceVersion, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	var have [3]int
	for n, part := range parts {
		v, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return false
		}
		have[n] = int(v)
	}
	for n, want := range version {
		if have[n] != want {
			return have[n] > want
		}
	}
	return true
}

// takesALAC reports if the TV plays the only sound format Ferry makes.
func (i *ReceiverInfo) takesALAC() bool {
	return i.Formats.Screen == 0 || i.Formats.Screen&soundALAC != 0
}

func (i *ReceiverInfo) SupportsFairPlaySAP() bool { return i.has(featureFairPlay) }

func (i *ReceiverInfo) SupportsLegacyPairing() bool { return i.has(featureLegacyPairing) }

func (i *ReceiverInfo) SupportsTransientPairing() bool {
	return i.hasAny(featureSystemPairing, featureTransientPairing)
}

func (i *ReceiverInfo) supportsCoreUtilsPairing() bool {
	return i.hasAny(featureUnifiedMedia, featureSystemPairing, featureCoreUtilsPairing, featureTransientPairing)
}

func (i *ReceiverInfo) isThirdPartyReceiver() bool {
	return i.hasAny(featureThirdParty, featureThirdParty2)
}

// PrefersLegacyPairing reports which kind of pairing to try first.
func (i *ReceiverInfo) PrefersLegacyPairing() bool {
	return !i.supportsCoreUtilsPairing() || i.isThirdPartyReceiver()
}

// RequiresPassword reports if a password is set on the TV.
func (i *ReceiverInfo) RequiresPassword() bool { return i.StatusFlags&needsPassword != 0 }

// PairingCredential is what the person has to type to pair.
type PairingCredential int

const (
	PairingCredentialNone PairingCredential = iota
	PairingCredentialPIN
	PairingCredentialPassword
)

// RequiredPairingCredential says what pairing needs. Newer TVs with a password
// ask for it with each request instead.
func (i *ReceiverInfo) RequiredPairingCredential() PairingCredential {
	switch {
	case i.RequiresPassword() && i.PrefersLegacyPairing():
		return PairingCredentialPassword
	case !i.RequiresPassword() && i.StatusFlags&needsPIN != 0:
		return PairingCredentialPIN
	}
	return PairingCredentialNone
}

// screen returns the TV's picture size, or 0, 0 if it didn't say.
func (i *ReceiverInfo) screen() (w, h int) {
	if len(i.Displays) == 0 {
		return 0, 0
	}
	d := i.Displays[0]
	if d.Pixels > 0 && d.Lines > 0 {
		return int(d.Pixels), int(d.Lines)
	}
	if d.Width > 0 && d.Height > 0 {
		return int(d.Width), int(d.Height)
	}
	return 0, 0
}

// videoSize returns the largest H.264 picture for this TV, up to 1080p.
func (i *ReceiverInfo) videoSize() (w, h int) {
	w, h = i.screen()
	if w == 0 {
		w, h = 1920, 1080
		if i.has(featureScreen) && !i.has(featureFullHD) {
			w, h = 1280, 720
		}
	}
	if len(i.Displays) > 0 {
		// A TV can prefer 720p and still take 1080p. Above that it means HEVC.
		if d := i.Displays[0]; d.MaxPixels > 0 && d.MaxLines > 0 && d.MaxPixels <= 1920 && d.MaxLines <= 1080 {
			w, h = max(w, int(d.MaxPixels)), max(h, int(d.MaxLines))
		}
	}
	if w < 1920 || h < 1080 {
		scale := math.Min(float64(w)/1920, float64(h)/1080)
		return int(math.Round(1920*scale)) &^ 1, int(math.Round(1080*scale)) &^ 1
	}
	return 1920, 1080
}

// pictureRate returns how many pictures a second this TV can take. The Apple
// TVs before the 4th generation can't decode 60 of them in full HD.
func (i *ReceiverInfo) pictureRate() int {
	old := strings.HasPrefix(i.Model, "AppleTV2,") || strings.HasPrefix(i.Model, "AppleTV3,")
	if len(i.Displays) > 0 && i.Displays[0].MaxRate > 0 {
		old = i.Displays[0].MaxRate < 50
	}
	if old {
		return 30
	}
	return 60
}

const (
	volumeNormal = -20
	volumeQuiet  = -27
	volumeLowest = -30
	volumeMuted  = -144
)

// startVolume picks the volume to start with, as Apple's sender does, and
// reports if the TV has to be told. db is NaN if the TV didn't say.
func (i *ReceiverInfo) startVolume(db float64) (float64, bool) {
	model, maker := strings.ToLower(i.Model), strings.ToLower(i.Manufacturer)
	fixQuiet, unknown := false, false
	switch {
	case strings.HasPrefix(model, "appletv"), strings.HasPrefix(model, "airport"):
		fixQuiet = true
	case strings.HasPrefix(model, "audioaccessory"), strings.HasPrefix(maker, "apple"),
		i.isThirdPartyReceiver() && i.has(featureThirdPartyTV):
	default:
		fixQuiet, unknown = true, true
	}
	muted := i.volumeKnown && i.Muted
	send := unknown
	switch {
	case math.IsNaN(db):
		db, send = volumeNormal, true
	case db > -1 && unknown:
		db = volumeNormal
	case db <= volumeLowest && fixQuiet:
		db, send = volumeQuiet, true
	case db == volumeMuted:
		muted = true
	}
	if muted {
		return volumeMuted, true
	}
	return db, send
}
