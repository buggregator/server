package netguard

import (
	"net"
	"testing"
)

func TestPolicyCheck(t *testing.T) {
	for _, c := range []struct {
		ip          string
		any, public bool // allowed under AnyAddress / PublicOnly
	}{
		{"169.254.169.254", false, false},        // AWS/GCP/Azure metadata
		{"169.254.170.2", false, false},          // ECS task metadata
		{"fd00:ec2::254", false, false},          // AWS IMDS over IPv6
		{"100.100.100.200", false, false},        // Alibaba Cloud metadata
		{"192.0.0.192", false, false},            // Oracle Cloud metadata
		{"::ffff:169.254.169.254", false, false}, // IPv4-mapped
		{"64:ff9b::a9fe:a9fe", false, false},     // NAT64 of 169.254.169.254
		{"fe80::1", false, false},
		{"0.0.0.0", false, false},
		{"::", false, false},
		{"224.0.0.1", false, false},
		{"127.0.0.1", true, false},
		{"::1", true, false},
		{"10.0.0.5", true, false},
		{"172.16.3.4", true, false},
		{"192.168.1.10", true, false},
		{"fd12:3456::1", true, false},
		{"100.64.1.1", true, false}, // CGNAT
		{"64:ff9b::808:808", true, true},
		{"8.8.8.8", true, true},
		{"2606:4700::1111", true, true},
	} {
		ip := net.ParseIP(c.ip)
		if got := AnyAddress.Check(ip) == nil; got != c.any {
			t.Errorf("AnyAddress %s allowed = %v, want %v", c.ip, got, c.any)
		}
		if got := PublicOnly.Check(ip) == nil; got != c.public {
			t.Errorf("PublicOnly %s allowed = %v, want %v", c.ip, got, c.public)
		}
	}
	if AnyAddress.Control("tcp", "not-an-ip:80", nil) == nil {
		t.Error("Control allowed a name: the dialer must give it a resolved IP")
	}
}
