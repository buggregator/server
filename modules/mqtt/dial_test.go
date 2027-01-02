package mqtt

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TLS fails for more reasons than a certificate we do not trust.
func TestDialState_TLS(t *testing.T) {
	for name, conf := range map[string]*tls.Config{
		"no TLS there":                       nil,
		"a client certificate wanted in 1.2": {ClientAuth: tls.RequireAnyClientCert, MaxVersion: tls.VersionTLS12},
		"a client certificate wanted in 1.3": {ClientAuth: tls.RequireAnyClientCert},
		"TLS 1.1 only":                       {MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11},
	} {
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		if conf == nil {
			srv.Start()
		} else {
			srv.TLS = conf
			srv.StartTLS()
		}
		t.Cleanup(srv.Close)
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := client.Get("https://" + srv.Listener.Addr().String())
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: no error", name)
			continue
		}
		if got := dialState(err); got != "tls_failed" {
			t.Errorf("%s is %s: %v", name, got, err)
		}
	}
}
