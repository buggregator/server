package localca

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
)

// The names of the files are what people have on disk and trust: they stay.
func TestCA_KeptBetweenRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	first, err := New(dir).Get()
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(dir).Get()
	if err != nil {
		t.Fatal(err)
	}
	if !first.Leaf.Equal(second.Leaf) {
		t.Fatal("a restart made another CA")
	}
	if fi, err := os.Stat(filepath.Join(dir, "proxy-ca.pem")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	crt, _ := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if string(crt) != string(certPEM(first)) {
		t.Fatal("ca.crt is not the CA certificate")
	}

	// The loaded CA signs certificates clients accept.
	host, err := generateHostCert(second, "api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(host.Certificate[0])
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(crt)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "api.example.com"}); err != nil {
		t.Fatal(err)
	}
}

func TestCA_BrokenFileIsKeptAndTheProxyStillStarts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy-ca.pem")
	if err := os.WriteFile(path, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ca, err := New(dir).Get(); err != nil || ca == nil {
		t.Fatalf("no CA in memory: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "not a key" {
		t.Fatal("the file was overwritten")
	}
}
