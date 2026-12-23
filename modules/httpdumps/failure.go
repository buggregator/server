package httpdumps

import (
	"encoding/json"
	"fmt"

	"github.com/buggregator/server/v2/modules/proxy"
)

// Failure: a call through the HTTP proxy, or one a mock rule forwarded, that
// the real API answered with 5xx or did not answer at all. A 5xx from a mock
// or proxy rule itself is no failure: the test asked for it. Nor is a replay:
// a person or an agent sent it, not the app.
func (p *previewMapper) Failure(payload json.RawMessage) (string, bool) {
	var data struct {
		Host    string `json:"host"`
		Error   string `json:"error"`
		Proxy   bool   `json:"proxy"`
		Replay  string `json:"replayed_from"`
		Request struct {
			Method string `json:"method"`
			URI    string `json:"uri"`
		} `json:"request"`
		Response struct {
			StatusCode int `json:"status_code"`
		} `json:"response"`
		ProxyRule struct {
			Action string `json:"action"`
		} `json:"proxy_rule"`
		Mock struct {
			Forwarded struct {
				Error string `json:"error"`
			} `json:"forwarded"`
		} `json:"mock"`
	}
	if json.Unmarshal(payload, &data) != nil {
		return "", false
	}
	// A "pass" rule only delays the call, so what the real API did counts,
	// unless the client gave up during the delay: the API was not called then.
	byRule := data.ProxyRule.Action != "" &&
		(data.ProxyRule.Action != proxy.ActionPass || data.Error == proxy.ClientLeft)
	if byRule || data.Replay != "" {
		return "", false
	}
	call := fmt.Sprintf("%s %s %s", data.Request.Method, data.Host, data.Request.URI)
	switch {
	case data.Response.StatusCode >= 500:
		return fmt.Sprintf("%s: HTTP %d", call, data.Response.StatusCode), true
	case data.Proxy && data.Error != "":
		return call + ": " + data.Error, true
	case data.Mock.Forwarded.Error != "":
		return call + ": " + data.Mock.Forwarded.Error, true
	}
	return "", false
}
