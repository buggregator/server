// Package netguard checks the addresses the server connects to when it
// fetches a URL someone else gave it (OpenAPI import, Sentry frame sources):
// the check runs at dial time on the resolved IP, so DNS names, rebinding and
// redirects are covered too.
package netguard

import (
	"fmt"
	"net"
	"syscall"
)

// metadataIPs are cloud metadata endpoints outside link-local
// (169.254.0.0/16 and fe80::/10 are refused as a whole): AWS IMDS over IPv6,
// Alibaba Cloud, Oracle Cloud.
var metadataIPs = []net.IP{
	net.ParseIP("fd00:ec2::254"),
	net.ParseIP("100.100.100.200"),
	net.ParseIP("192.0.0.192"),
}

// nat64 is the well-known NAT64 prefix: 64:ff9b::a9fe:a9fe reaches
// 169.254.169.254 through a NAT64 gateway.
var nat64 = &net.IPNet{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)}

// IsMetadataIP reports whether ip is a known cloud metadata endpoint.
func IsMetadataIP(ip net.IP) bool {
	for _, m := range metadataIPs {
		if m.Equal(ip) {
			return true
		}
	}
	return false
}

// Forbidden reports whether ip is never fetched from, whatever the policy:
// cloud metadata, link-local, unspecified and multicast addresses, also
// behind NAT64.
func Forbidden(ip net.IP) bool {
	if nat64.Contains(ip) {
		if v4 := net.IP(ip.To16()[12:16]); Forbidden(v4) {
			return true
		}
	}
	return IsMetadataIP(ip) || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

// Local reports whether ip is loopback or private (RFC 1918, fc00::/7) or
// shared address space (100.64.0.0/10, CGNAT).
func Local(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip)
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// Policy says which addresses besides the forbidden ones may be dialed.
type Policy int

const (
	// AnyAddress allows loopback, private and public addresses.
	AnyAddress Policy = iota
	// PublicOnly allows public addresses only.
	PublicOnly
)

// Check returns an error when ip may not be dialed under p.
func (p Policy) Check(ip net.IP) error {
	switch {
	case ip == nil:
		return fmt.Errorf("not an IP address")
	case Forbidden(ip):
		return fmt.Errorf("%s is a cloud metadata, link-local or special address", ip)
	case p == PublicOnly && Local(ip):
		return fmt.Errorf("%s is a local or private address", ip)
	}
	return nil
}

// Control is a net.Dialer Control for p: it runs before connect, with the
// address actually dialed.
func (p Policy) Control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if err := p.Check(net.ParseIP(host)); err != nil {
		return fmt.Errorf("address not allowed: %w", err)
	}
	return nil
}
