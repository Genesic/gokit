// Package clientip returns the visitor's address for a server behind nginx,
// when nginx is the outermost proxy and sets X-Real-IP to $remote_addr on
// every request it proxies.
//
// The TCP peer decides whether the header is believed. Visitors reach nginx
// from public addresses, so a peer on a loopback or private address
// (127.0.0.0/8, ::1, 10/8, 172.16/12, 192.168/16, fc00::/7) is nginx on the
// same host or in the same network, and its X-Real-IP is the visitor. A peer
// on a public address bypassed nginx: its X-Real-IP is ignored and the peer
// itself is the visitor. Any machine in the private network is trusted too; use
// New to trust only given addresses.
package clientip

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// Header is the header nginx sets to the visitor's address.
const Header = "X-Real-IP"

// From returns the visitor's address, normalized (IPv4-mapped IPv6 as IPv4,
// no zone). It is "" when the address is unknown: a trusted peer sent no valid
// X-Real-IP (an nginx location without proxy_set_header X-Real-IP), or
// RemoteAddr is not an IP. Callers must not treat "" as one shared visitor,
// e.g. must not count it in a rate limit.
func From(r *http.Request) string {
	return resolve(r, isInternal)
}

// Resolver is From with its own list of trusted proxies.
type Resolver struct {
	trusted []netip.Prefix
}

// New returns a Resolver that believes X-Real-IP only from peers in the given
// prefixes ("10.140.0.5/32") or addresses ("10.140.0.5").
func New(trusted ...string) (*Resolver, error) {
	res := &Resolver{}
	for _, s := range trusted {
		s = strings.TrimSpace(s)
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return nil, fmt.Errorf("clientip: trusted proxy %q is not an address or prefix", s)
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		res.trusted = append(res.trusted, p.Masked())
	}
	return res, nil
}

// From is the package-level From, trusting only the Resolver's prefixes.
func (res *Resolver) From(r *http.Request) string {
	return resolve(r, func(a netip.Addr) bool {
		for _, p := range res.trusted {
			if p.Contains(a) {
				return true
			}
		}
		return false
	})
}

func resolve(r *http.Request, trusted func(netip.Addr) bool) string {
	peer, ok := parsePeer(r.RemoteAddr)
	if !ok {
		return ""
	}
	if !trusted(peer) {
		return peer.String()
	}
	a, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get(Header)))
	if err != nil {
		return ""
	}
	return normalize(a).String()
}

// parsePeer reads RemoteAddr, which net/http sets to "ip:port".
func parsePeer(remote string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		return normalize(ap.Addr()), true
	}
	if a, err := netip.ParseAddr(remote); err == nil {
		return normalize(a), true
	}
	return netip.Addr{}, false
}

func normalize(a netip.Addr) netip.Addr {
	return a.WithZone("").Unmap()
}

func isInternal(a netip.Addr) bool {
	return a.IsLoopback() || a.IsPrivate()
}
