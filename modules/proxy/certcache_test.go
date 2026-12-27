package proxy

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
		c.put(fmt.Sprintf("h%d", i), certUntil(year))
	}
	if c.get("h0") == nil { // used again: h1 is the oldest now
		t.Fatal("h0 is lost before the cache is full")
	}
	c.put("new", certUntil(year))

	if len(c.byHost) != maxHostCerts || c.recent.Len() != maxHostCerts {
		t.Errorf("size = %d/%d, want %d", len(c.byHost), c.recent.Len(), maxHostCerts)
	}
	if c.get("h1") != nil {
		t.Error("h1, not used for the longest time, is still kept")
	}
	if c.get("h0") == nil || c.get("new") == nil {
		t.Error("a host used last is lost")
	}
}

func TestCertCache_DropsACertificateThatEnds(t *testing.T) {
	var c certCache
	c.put("a.test", certUntil(time.Now().Add(hostCertRenewBefore/2)))
	if c.get("a.test") != nil || len(c.byHost) != 0 || c.recent.Len() != 0 {
		t.Error("a certificate about to end is still served")
	}
}

func TestCertForHost_ReusesTheCertificate(t *testing.T) {
	ca, err := generateCA()
	if err != nil {
		t.Fatal(err)
	}
	s := &proxyServer{ca: ca}
	first, err := s.certForHost("a.test")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.certForHost("a.test")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("a second certificate was made for the same host")
	}
}
