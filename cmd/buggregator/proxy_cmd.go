package main

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const proxyUsage = `Usage: buggregator proxy trust [--url http://127.0.0.1:8000] [--out buggregator-proxy-ca.crt]

Saves the CA certificate of a running Buggregator's HTTP proxy and shows how to
trust it. Nothing in the system is changed.
`

// proxyCommand runs "buggregator proxy …" and returns the exit code.
func proxyCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "trust" {
		fmt.Fprint(stderr, proxyUsage)
		return 2
	}
	fs := flag.NewFlagSet("proxy trust", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, proxyUsage) }
	server := fs.String("url", "http://127.0.0.1:8000", "Buggregator's address")
	out := fs.String("out", "buggregator-proxy-ca.crt", "where to save the certificate")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	raw, cert, err := fetchProxyCA(*server)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	path, err := filepath.Abs(*out)
	if err == nil {
		err = os.WriteFile(path, raw, 0o644)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Saved %s\nSHA-256 %x\nValid until %s\n\n%s", path, sha256.Sum256(cert.Raw),
		cert.NotAfter.Format("2006-01-02"), trustHelp(runtime.GOOS, path))
	return 0
}

func fetchProxyCA(server string) ([]byte, *x509.Certificate, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(strings.TrimSuffix(server, "/") + "/api/proxy/ca.crt")
	if err != nil {
		return nil, nil, fmt.Errorf("cannot reach Buggregator (is it running? try --url): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, fmt.Errorf("%s has no proxy certificate: is the proxy module off (modules.proxy, CLIENT_SUPPORTED_EVENTS)?", server)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%s answered %s", server, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, nil, fmt.Errorf("%s did not send a certificate: is it Buggregator 2.23 or newer?", server)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return raw, cert, nil
}

// trustHelp lists the ways to trust the certificate: per process first, the
// whole system last.
func trustHelp(goos, path string) string {
	q := `"` + path + `"`
	set, system := "export ", ""
	switch goos {
	case "windows":
		set = "set "
		system = "certutil -user -addstore Root " + q
	case "darwin":
		system = "security add-trusted-cert -r trustRoot -k ~/Library/Keychains/login.keychain-db " + q
	default:
		system = "Debian, Ubuntu, Alpine:\n    sudo cp " + q + " /usr/local/share/ca-certificates/ && sudo update-ca-certificates\n" +
			"  Fedora, RHEL:\n    sudo cp " + q + " /etc/pki/ca-trust/source/anchors/ && sudo update-ca-trust"
	}
	env := func(name string) string {
		if goos == "windows" {
			return set + name + "=" + path
		}
		return set + name + "=" + q
	}
	return "Send an application's calls through the proxy (use your own address if the port is mapped):\n" +
		"  " + set + "HTTP_PROXY=http://127.0.0.1:8080\n" +
		"  " + set + "HTTPS_PROXY=http://127.0.0.1:8080\n\n" +
		"Trust the certificate in one application:\n" +
		"  curl:             curl --cacert " + q + " ...\n" +
		"  Node.js:          " + env("NODE_EXTRA_CA_CERTS") + "\n" +
		"  Python requests:  " + env("REQUESTS_CA_BUNDLE") + "\n" +
		"  PHP:              curl.cainfo and openssl.cafile in php.ini\n" +
		"  Go (Linux), Ruby:  " + env("SSL_CERT_FILE") + "\n" +
		"  Python requests then trusts only this certificate, so use it for calls through the proxy;\n" +
		"  others may still trust the system's too.\n\n" +
		"Or trust it in the whole system (anyone with this server's CA key could then read your HTTPS traffic):\n" +
		"  " + system + "\n"
}
