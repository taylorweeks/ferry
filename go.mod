module ferry

go 1.25.0

require (
	github.com/grandcat/zeroconf v1.0.0
	golang.org/x/crypto v0.31.0
	golang.org/x/sys v0.28.0
	howett.net/plist v1.0.1
)

require (
	github.com/cenkalti/backoff v2.2.1+incompatible // indirect
	github.com/miekg/dns v1.1.62 // indirect
	golang.org/x/mod v0.22.0 // indirect
	golang.org/x/net v0.33.0 // indirect
	golang.org/x/sync v0.10.0 // indirect
	golang.org/x/tools v0.28.0 // indirect
)

// Keeps the network card for IPv6 link-local addresses (grandcat/zeroconf#117).
replace github.com/grandcat/zeroconf v1.0.0 => github.com/jclab-joseph/zeroconf v0.0.0-20231207120421-09af95e78527
