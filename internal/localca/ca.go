// Package localca keeps the CA of Buggregator and signs with it the certificates
// of the hosts it stands for: of the HTTP proxy and of MQTT over TLS. Clients
// trust one certificate for both.
package localca

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The CA is kept on disk, so a client that was told to trust it keeps
// working after a restart. Without a directory, or when it cannot be used,
// the CA lives in memory until the process ends.

const (
	caKeyFile  = "proxy-ca.pem" // certificate and private key, 0600
	caCertFile = "ca.crt"       // the certificate alone, for clients
	// caRenewBefore: a CA this close to its end is replaced at start.
	caRenewBefore = 30 * 24 * time.Hour
)

// Store loads or creates the CA once.
type Store struct {
	dir  string // "" = memory only
	once sync.Once
	cert *tls.Certificate
	err  error
}

// New keeps the CA in dir, "" makes a new one for this run.
func New(dir string) *Store { return &Store{dir: dir} }

// ServeHTTP answers with the certificate. It is public, like any CA's:
// containers and scripts fetch it with plain curl. The key never leaves the
// server.
func (c *Store) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	ca, err := c.Get()
	if err != nil {
		http.Error(w, "the proxy has no CA certificate", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", `attachment; filename="buggregator-proxy-ca.crt"`)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(certPEM(ca))
}

// Get returns the CA with its key.
func (c *Store) Get() (*tls.Certificate, error) {
	c.once.Do(func() {
		if c.dir != "" {
			if c.cert, c.err = loadOrCreateCA(c.dir); c.err == nil {
				slog.Info("CA certificate", "file", filepath.Join(c.dir, caCertFile))
				return
			}
			slog.Warn("the CA cannot be kept on disk, using one for this run only", "dir", c.dir, "err", c.err)
		}
		c.cert, c.err = generateCA()
	})
	return c.cert, c.err
}

func loadOrCreateCA(dir string) (*tls.Certificate, error) {
	path := filepath.Join(dir, caKeyFile)
	ca, err := readCA(path)
	switch {
	case err == nil && time.Until(ca.Leaf.NotAfter) > caRenewBefore:
	case err == nil:
		slog.Warn("the CA certificate is about to expire, making a new one: clients must trust it again")
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		fallthrough
	case errors.Is(err, fs.ErrNotExist):
		if ca, err = createCA(dir, path); err != nil {
			return nil, err
		}
	default:
		// A file we cannot read is left alone: it may be someone's trusted CA.
		return nil, err
	}

	crt, want := filepath.Join(dir, caCertFile), certPEM(ca)
	if have, err := os.ReadFile(crt); err != nil || !bytes.Equal(have, want) {
		if err := os.WriteFile(crt, want, 0o644); err != nil {
			slog.Warn("proxy: cannot write the CA certificate file", "err", err)
		}
	}
	return ca, nil
}

func readCA(path string) (*tls.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(raw, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !pair.Leaf.IsCA {
		return nil, fmt.Errorf("%s: not a CA certificate", path)
	}
	return &pair, nil
}

// createCA writes a new CA to path. The file appears whole or not at all; when
// another process made one at the same moment, that one is used.
func createCA(dir, path string) (*tls.Certificate, error) {
	ca, err := generateCA()
	if err != nil {
		return nil, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(ca.PrivateKey)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, caKeyFile+".*") // 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(certPEM(ca), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})...))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readCA(path)
		}
		// No hard links here (some mounted volumes).
		if err := os.Rename(tmp.Name(), path); err != nil {
			return nil, err
		}
	}
	return ca, nil
}

// certPEM is the CA certificate without its key.
func certPEM(ca *tls.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]})
}
