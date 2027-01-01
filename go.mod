module ferry

go 1.26.0

require (
	github.com/grandcat/zeroconf v1.0.0
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
	howett.net/plist v1.0.1
)

require (
	github.com/cenkalti/backoff v2.2.1+incompatible // indirect
	github.com/miekg/dns v1.1.75 // indirect
	golang.org/x/net v0.65.0 // indirect
)

// Keeps the network card for IPv6 link-local addresses (grandcat/zeroconf#117).
replace github.com/grandcat/zeroconf v1.0.0 => github.com/jclab-joseph/zeroconf v0.0.0-20231207120421-09af95e78527
