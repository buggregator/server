package localca

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"testing"
	"time"
)

func certUntil(end time.Time) *tls.Certificate {
	return &tls.Certificate{Leaf: &x509.Certificate{NotAfter: end}}
}

func TestCertCache_KeepsTheHostsUsedLast(t *testing.T) {
	var c certCache
	year := time.Now().AddDate(1, 0, 0)
	for i := range maxHostCerts {
		c.put(hostKey{host: fmt.Sprintf("h%d", i)}, certUntil(year))
	}
	if c.get(hostKey{host: "h0"}) == nil { // used again: h1 is the oldest now
		t.Fatal("h0 is lost before the cache is full")
	}
	c.put(hostKey{host: "new"}, certUntil(year))

	if len(c.byHost) != maxHostCerts || c.recent.Len() != maxHostCerts {
		t.Errorf("size = %d/%d, want %d", len(c.byHost), c.recent.Len(), maxHostCerts)
	}
	if c.get(hostKey{host: "h1"}) != nil {
		t.Error("h1, not used for the longest time, is still kept")
	}
	if c.get(hostKey{host: "h0"}) == nil || c.get(hostKey{host: "new"}) == nil {
		t.Error("a host used last is lost")
	}
}

func TestCertCache_DropsACertificateThatEnds(t *testing.T) {
	var c certCache
	c.put(hostKey{host: "a.test"}, certUntil(time.Now().Add(hostCertRenewBefore/2)))
	if c.get(hostKey{host: "a.test"}) != nil || len(c.byHost) != 0 || c.recent.Len() != 0 {
		t.Error("a certificate about to end is still served")
	}
}

func TestHosts_ReusesTheCertificate(t *testing.T) {
	h := NewHosts(New(""))
	first, err := h.Cert("a.test")
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.Cert("a.test")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("a second certificate was made for the same host")
	}
}

// TestHosts_MadeUpName: a name made up by a client does not take the place of
// the certificate with other names.
func TestHosts_MadeUpName(t *testing.T) {
	h := NewHosts(New(""))
	if _, err := h.Cert("a.test 127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	cert, err := h.Cert("a.test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.Leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Error(err)
	}
}
