package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

// api is a running Buggregator.
type api struct {
	base, token string
	client      *http.Client
}

func newAPI(base, token string) (*api, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return nil, fmt.Errorf("%q is no address of a Buggregator (http://127.0.0.1:8000)", secrets.URL(base))
	}
	// No proxy: HTTP_PROXY of the environment may be Buggregator itself.
	return &api{base: strings.TrimRight(base, "/"), token: token, client: &http.Client{Timeout: time.Minute, Transport: &http.Transport{}}}, nil
}

// at is the path of an address at this Buggregator, "" when it leads elsewhere.
// localhost and 127.0.0.1 are one.
func (a *api) at(address string) string {
	place := func(u *url.URL) string {
		host, port := strings.ToLower(u.Hostname()), u.Port()
		if ip := net.ParseIP(host); host == "localhost" || ip != nil && ip.IsLoopback() {
			host = "localhost"
		}
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[strings.ToLower(u.Scheme)]
		}
		return net.JoinHostPort(host, port)
	}
	u, err := url.Parse(address)
	base, baseErr := url.Parse(a.base)
	if err != nil || baseErr != nil || place(u) != place(base) {
		return ""
	}
	path, ok := strings.CutPrefix(u.Path, base.Path)
	if !ok {
		return ""
	}
	return strings.TrimRight(path, "/")
}

// apiError is an answer of Buggregator that is no success.
type apiError struct {
	status       int
	text, reason string
}

func (e *apiError) Error() string { return e.text }

// reasonOf is what a refusal of Buggregator is about, "" for other errors.
func reasonOf(err error) string {
	var e *apiError
	if errors.As(err, &e) {
		return e.reason
	}
	return ""
}

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

// do sends a request once and reads the answer into out.
func (a *api) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	// A POST with a body that can be read again is otherwise sent twice when a
	// kept connection breaks.
	req.GetBody = nil
	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach Buggregator at %s (is it running? try -to): %w", a.base, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var said struct {
			Message, Reason string
			Description     string `json:"error_description"` // of a sign-in
		}
		_ = json.Unmarshal(raw, &said)
		if resp.StatusCode == http.StatusUnauthorized {
			said.Message = "Buggregator wants a sign-in: put your token into BUGGREGATOR_TOKEN"
		}
		return &apiError{resp.StatusCode, firstOf(said.Message, said.Description, "Buggregator answered "+resp.Status), said.Reason}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return a.noDebugger()
	}
	return nil
}

func (a *api) noDebugger() error {
	return fmt.Errorf("%s has no MCP debugger: an older Buggregator, or its module mcp-debug is off", a.base)
}

// check asks whether the MCP debugger is there.
func (a *api) check() error {
	var status struct{ Enabled bool }
	err := a.do(context.Background(), "GET", "/api/mcp/status", nil, &status)
	if statusOf(err) == http.StatusNotFound || err == nil && !status.Enabled {
		return a.noDebugger()
	}
	return err
}

// apiServer is a server as Buggregator lists it.
type apiServer struct{ ID, Name, Project, Transport, Target string }

func (a *api) servers() ([]apiServer, error) {
	var list struct{ Data []apiServer }
	err := a.do(context.Background(), "GET", "/api/mcp/servers", nil, &list)
	return list.Data, err
}
