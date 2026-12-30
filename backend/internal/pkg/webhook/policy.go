// Package webhook sends notifications to an address the user typed (issue #358,
// design in #350): signed as the Standard Webhooks spec says, and never to an
// address inside Gembo's own network.
//
// A user types the address and Gembo's server calls it, so what may be called is
// a public address over https: the address is checked when the connection is
// made, after the name was resolved, so that a name that answers with another
// address later does not pass, redirects are not followed, and the reply's body
// is not kept.
package webhook

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

// maxURL is the longest address that is taken.
const maxURL = 2048

// Policy says what may be called. The zero value takes public addresses over
// https and nothing else.
type Policy struct {
	// AllowLoopback takes plain http and https to this machine when the address
	// says so (localhost, 127.0.0.1, [::1]); GEMBO_ENV dev and ci set it.
	AllowLoopback bool
	// Allowed are networks the server's owner lets a webhook reach although they
	// are not public (notifications.allowed_networks).
	Allowed []netip.Prefix
}

// ParseNetworks reads the allow-list of the server's configuration.
func ParseNetworks(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range list {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		p, err := netip.ParsePrefix(item)
		if err != nil {
			addr, addrErr := netip.ParseAddr(item)
			if addrErr != nil {
				return nil, fmt.Errorf("%q is not a network such as 10.0.0.0/8, or an address", item)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// notPublic are the ranges of special use that the address's own tests do not
// name. For IPv6 everything outside 2000::/3 is refused as well.
var notPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		// Inside 2000::/3: protocol assignments (Teredo among them),
		// documentation and 6to4, which carries an IPv4 address inside it.
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

var globalIPv6 = netip.MustParsePrefix("2000::/3")

// public reports whether addr is an address of the public internet: not this
// machine, a private or link-local network (a cloud's metadata service is at
// 169.254.169.254), a shared one, or one that is set aside.
func public(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
		return false
	}
	if addr.Is6() && !globalIPv6.Contains(addr) {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// allows reports whether a connection to addr is made. local is that the
// address the user typed names this machine.
func (p Policy) allows(addr netip.Addr, local bool) bool {
	addr = addr.Unmap()
	if public(addr) || (local && p.AllowLoopback && addr.IsLoopback()) {
		return true
	}
	for _, n := range p.Allowed {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// isLocalName reports whether host is how this machine is written in an address.
func isLocalName(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// CheckURL returns why raw may not be a webhook's address. Its errors never hold
// it: it may carry a secret. An address given as a name is checked again when it
// is called, after it was resolved.
func (p Policy) CheckURL(raw string) (*url.URL, error) {
	if len(raw) > maxURL {
		return nil, fmt.Errorf("the address is over %d characters", maxURL)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return nil, errors.New("the address is not a URL with a host, such as https://example.com/hook")
	}
	switch {
	case u.User != nil:
		return nil, errors.New("the address must not hold a user or a password: the message is signed instead")
	case u.Fragment != "":
		return nil, errors.New("the address must not have a # part")
	}
	local := isLocalName(u.Hostname())
	switch u.Scheme {
	case "https":
	case "http":
		if !p.AllowLoopback || !local {
			return nil, errors.New("the address must be https (plain http reaches only this machine, in dev and ci)")
		}
	default:
		return nil, errors.New("the address must be https")
	}
	addr, err := netip.ParseAddr(u.Hostname())
	switch {
	case err == nil && !p.allows(addr, local):
		return nil, fmt.Errorf("%s is not a public address, and a webhook may not reach it", addr)
	case err != nil && local && !p.allows(netip.AddrFrom4([4]byte{127, 0, 0, 1}), local):
		return nil, errors.New("localhost is this machine, which a webhook may not reach")
	}
	return u, nil
}

// minShownPath is how much of an address after its host there must be before its
// last characters are shown: of a short one they would be most of it.
const minShownPath = 12

// Hint is an address as it may be shown: its host, and the last four characters
// when there is enough besides them that they give nothing away.
func Hint(u *url.URL) string {
	rest := u.EscapedPath()
	if u.RawQuery != "" {
		rest += "?" + u.RawQuery
	}
	if len(rest) < minShownPath {
		return u.Host
	}
	return u.Host + "/…" + rest[len(rest)-4:]
}
