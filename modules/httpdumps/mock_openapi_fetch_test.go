package httpdumps

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The OpenAPI import by URL never reaches cloud metadata, directly or by a
// redirect, ignores proxy settings, and keeps importing from localhost.
func TestOpenAPIFetch_Guard(t *testing.T) {
	spec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(petSpec))
	}))
	defer spec.Close()
	redirect := func(to string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, to, http.StatusFound)
		}))
	}
	toMetadata := redirect("http://169.254.169.254/latest/meta-data/")
	defer toMetadata.Close()
	toMetadataV6 := redirect("http://[fd00:ec2::254]/latest/meta-data/")
	defer toMetadataV6.Close()
	toFile := redirect("file:///etc/passwd")
	defer toFile.Close()
	toSpec := redirect(spec.URL + "/openapi.yaml")
	defer toSpec.Close()

	anyMode := newOpenAPIFetcher(OpenAPIFetchAny)
	public := newOpenAPIFetcher(OpenAPIFetchPublic)
	off := newOpenAPIFetcher(OpenAPIFetchOff)
	for _, c := range []struct {
		name  string
		fetch openAPIFetcher
		url   string
		err   string // "" = the spec is downloaded
	}{
		{"localhost", anyMode, spec.URL + "/openapi.yaml", ""},
		{"localhost by redirect", anyMode, toSpec.URL, ""},
		{"default mode", defaultOpenAPIFetcher, spec.URL, ""},
		{"metadata", anyMode, "http://169.254.169.254/latest/meta-data/", "not allowed"},
		{"metadata ipv6", anyMode, "http://[fd00:ec2::254]/", "not allowed"},
		{"metadata ipv4-mapped", anyMode, "http://[::ffff:169.254.169.254]/", "not allowed"},
		{"alibaba metadata", anyMode, "http://100.100.100.200/latest/meta-data/", "not allowed"},
		{"redirect to metadata", anyMode, toMetadata.URL, "not allowed"},
		{"redirect to metadata ipv6", anyMode, toMetadataV6.URL, "not allowed"},
		{"redirect to file", anyMode, toFile.URL, "redirect to a file url"},
		{"metadata, public mode", public, "http://169.254.169.254/", "not allowed"},
		{"localhost, public mode", public, spec.URL, "local or private address"},
		{"localhost, unknown mode", newOpenAPIFetcher("all"), spec.URL, "local or private address"},
		{"off", off, spec.URL, "is off"},
		{"not http", anyMode, "file:///etc/passwd", "http or https"},
	} {
		t.Run(c.name, func(t *testing.T) {
			data, err := c.fetch(context.Background(), c.url)
			if c.err == "" {
				if err != nil || !strings.Contains(string(data), "Shop API") {
					t.Fatalf("download: %v", err)
				}
				return
			}
			if err == nil || !errors.Is(err, errOpenAPI) || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("err = %v, want one with %q", err, c.err)
			}
		})
	}
}

// HTTP_PROXY would hide the target from the address check: the download
// never goes through it.
func TestOpenAPIFetch_IgnoresProxy(t *testing.T) {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(petSpec))
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)

	if tr := openAPIClient(0).Transport.(*http.Transport); tr.Proxy != nil {
		t.Fatal("transport has a proxy func")
	}
	if _, err := newOpenAPIFetcher(OpenAPIFetchAny)(context.Background(), "http://spec.invalid/openapi.yaml"); err == nil {
		t.Fatal("spec.invalid was downloaded: through the proxy")
	}
	if hits.Load() != 0 {
		t.Fatalf("proxy got %d requests", hits.Load())
	}
}

// The import (API and MCP share it) answers a refused URL as a url error and
// stores nothing.
func TestOpenAPIImport_RefusesMetadata(t *testing.T) {
	env := newMockEnv(t, nil)
	_, err := importOpenAPI(context.Background(), env.mod.mocks, OpenAPIImport{URL: "http://169.254.169.254/latest/meta-data/"}, "mcp")
	var verr ValidationError
	if !errors.As(err, &verr) || !strings.Contains(verr["url"], "not allowed") {
		t.Fatalf("err = %v", err)
	}
	if n := len(env.mod.mocks.list()); n != 0 {
		t.Fatalf("%d rules stored", n)
	}

	env.mod.SetOpenAPIFetch(OpenAPIFetchOff)
	if _, err := importOpenAPI(context.Background(), env.mod.mocks, OpenAPIImport{URL: "http://127.0.0.1:1/"}, "api"); err == nil || !strings.Contains(err.Error(), "off") {
		t.Fatalf("off mode: %v", err)
	}
}
