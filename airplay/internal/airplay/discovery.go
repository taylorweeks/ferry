package airplay

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"

	"github.com/grandcat/zeroconf"
)

// AirPlayDevice is a TV found on the network.
type AirPlayDevice struct {
	Name, Model, DeviceID, IP string
	Port                      int
}

// BrowseAirPlayDevices calls found for every AirPlay screen until ctx ends.
func BrowseAirPlayDevices(ctx context.Context, found func(AirPlayDevice)) error {
	cards, kinds, err := homeCards()
	if err != nil {
		return err
	}
	if len(cards) == 0 {
		return errors.New("this PC isn't on a network")
	}
	resolver, err := zeroconf.NewResolver(zeroconf.SelectIfaces(cards), zeroconf.SelectIPTraffic(kinds))
	if err != nil {
		return err
	}
	entries := make(chan *zeroconf.ServiceEntry, 16)
	if err := resolver.Browse(ctx, "_airplay._tcp", "local.", entries); err != nil {
		return err
	}
	zones := map[int]string{}
	for _, card := range cards {
		zones[card.Index] = card.Name
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case entry, ok := <-entries:
			if !ok {
				return errors.Join(ctx.Err(), errors.New("the search for TVs stopped"))
			}
			txt := parseTXT(entry.Text)
			ip := reachable(entry, zones[entry.ReceivedIfIndex])
			if ip == "" || !showsPictures(txt) {
				continue
			}
			found(AirPlayDevice{
				Name: unescapeDNSName(entry.Instance), Model: txt["model"], DeviceID: txt["deviceid"], IP: ip, Port: entry.Port,
			})
		}
	}
}

// showsPictures tells TVs from speakers. When an advert doesn't say, the TV's
// own info does later.
func showsPictures(txt map[string]string) bool {
	features := parseFeatures(txt["features"])
	if features == 0 {
		long, _ := parseFeatureSet(txt["fex"])
		features = long.low()
	}
	return features == 0 || features>>featureScreen&1 != 0
}

// homeCards lists the network cards a TV could be on.
func homeCards() (cards []net.Interface, kinds zeroconf.IPType, err error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, 0, err
	}
	const need = net.FlagUp | net.FlagMulticast
	const avoid = net.FlagLoopback | net.FlagPointToPoint
	for _, card := range all {
		if card.Flags&(need|avoid) != need || isVirtual(card.Name) {
			continue
		}
		addrs, _ := card.Addrs()
		var kind zeroconf.IPType
		for _, addr := range addrs {
			n, ok := addr.(*net.IPNet)
			switch {
			case !ok || n.IP.IsUnspecified() || n.IP.IsMulticast():
			case n.IP.To4() == nil:
				kind |= zeroconf.IPv6
			case !n.IP.IsLinkLocalUnicast():
				kind |= zeroconf.IPv4
			}
		}
		if kind != 0 {
			cards = append(cards, card)
			kinds |= kind
		}
	}
	return cards, kinds, nil
}

func isVirtual(name string) bool {
	name = strings.ToLower(name)
	for _, prefix := range []string{"bluetooth", "docker", "tailscale", "tap", "tun", "wg", "zt"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// reachable picks the best address of a TV.
func reachable(entry *zeroconf.ServiceEntry, zone string) string {
	if len(entry.AddrIPv4) > 0 {
		return entry.AddrIPv4[0].String()
	}
	local := ""
	for _, ip := range entry.AddrIPv6 {
		switch {
		case !ip.IsLinkLocalUnicast():
			return ip.String()
		case zone != "" && local == "":
			local = (&net.IPAddr{IP: ip, Zone: zone}).String()
		}
	}
	return local
}

// txtRecords splits the raw form of a network advert.
func txtRecords(data []byte) (records []string) {
	for len(data) > 0 && int(data[0]) < len(data) {
		records = append(records, string(data[1:1+data[0]]))
		data = data[1+int(data[0]):]
	}
	return records
}

func parseTXT(records []string) map[string]string {
	m := make(map[string]string, len(records))
	for _, r := range records {
		k, v, _ := strings.Cut(r, "=")
		m[k] = v
	}
	return m
}

// unescapeDNSName turns "Living\ Room\ \040" back into plain text.
func unescapeDNSName(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if i+3 < len(s) {
				if n, err := strconv.ParseUint(s[i+1:i+4], 10, 8); err == nil {
					b = append(b, byte(n))
					i += 3
					continue
				}
			}
			i++
		}
		b = append(b, s[i])
	}
	return string(b)
}

// parseFeatures reads "0xLOW,0xHIGH", or a single number.
func parseFeatures(s string) uint64 {
	low, high, two := strings.Cut(s, ",")
	bits := 64
	if two {
		bits = 32
	}
	l, err := strconv.ParseUint(strings.TrimSpace(low), 0, bits)
	if err != nil || !two {
		return l
	}
	h, err := strconv.ParseUint(strings.TrimSpace(high), 0, bits)
	if err != nil {
		return 0
	}
	return h<<32 | l
}
