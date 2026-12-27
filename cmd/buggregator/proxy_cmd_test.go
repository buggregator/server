package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/app"
	"github.com/buggregator/server/v2/modules/proxy"
)

func TestProxyTrust(t *testing.T) {
	mux := http.NewServeMux()
	proxy.New("").RegisterRoutes(mux, nil)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	file := filepath.Join(t.TempDir(), "ca.crt")
	var out, errOut bytes.Buffer
	if code := proxyCommand([]string{"trust", "--url", srv.URL + "/", "--out", file}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if raw, _ := os.ReadFile(file); !strings.HasPrefix(string(raw), "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("saved %q", raw)
	}
	if !strings.Contains(out.String(), file) || !strings.Contains(out.String(), "SHA-256 ") {
		t.Fatalf("output: %s", out.String())
	}

	// An older server answers unknown paths with the UI: not a certificate.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>")) }))
	defer old.Close()
	file = filepath.Join(t.TempDir(), "ca.crt")
	if code := proxyCommand([]string{"trust", "--url", old.URL, "--out", file}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d for a page that is no certificate", code)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a file was written")
	}

	// The proxy module is off: the route is not there.
	off := httptest.NewServer(http.NotFoundHandler())
	defer off.Close()
	errOut.Reset()
	if code := proxyCommand([]string{"trust", "--url", off.URL, "--out", file}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "proxy module off") {
		t.Fatalf("exit %d with the proxy off: %s", code, errOut.String())
	}
	if code := proxyCommand(nil, &out, &errOut); code != 2 {
		t.Fatalf("exit %d without a subcommand", code)
	}
}

func TestProxyRulesFromConfig(t *testing.T) {
	five := 5
	got := proxyRules([]app.ProxyRuleDef{{Host: "a", Delay: "2s", Jitter: "500ms"}, {Host: "b", Probability: &five, Delay: "soon"}})
	if got[0].DelayMs != 2000 || got[0].JitterMs != 500 || got[0].Probability != 100 {
		t.Errorf("first rule: %+v", got[0])
	}
	if got[1].DelayMs != 0 || got[1].Probability != 5 {
		t.Errorf("second rule: %+v", got[1])
	}
}
