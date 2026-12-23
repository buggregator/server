package httpdumps

import (
	"testing"

	"github.com/buggregator/server/v2/modules/proxy"
)

func TestFailure(t *testing.T) {
	for _, tt := range []struct {
		name, payload, want string // want "" = no failure
	}{
		{"incoming dump", `{"host":"a","request":{"method":"POST","uri":"x"}}`, ""},
		{"proxied 200", `{"host":"a","proxy":true,"request":{"method":"GET","uri":"x"},"response":{"status_code":200}}`, ""},
		{"proxied 500", `{"host":"a","proxy":true,"request":{"method":"GET","uri":"x"},"response":{"status_code":500}}`, "GET a x: HTTP 500"},
		{"proxy got no answer", `{"host":"a","proxy":true,"error":"refused","request":{"method":"GET","uri":"x"}}`, "GET a x: refused"},
		{"mock answers 500 itself", `{"host":"a","request":{"method":"GET","uri":"x"},"mock":{"status":500}}`, ""},
		{"proxy rule answers 500 itself", `{"host":"a","proxy":true,"proxy_rule":{"action":"respond"},"request":{"method":"GET","uri":"x"},"response":{"status_code":500}}`, ""},
		{"proxy rule resets", `{"host":"a","proxy":true,"proxy_rule":{"action":"reset"},"error":"connection reset by a proxy rule","request":{"method":"GET","uri":"x"}}`, ""},
		{"proxy rule times out", `{"host":"a","proxy":true,"proxy_rule":{"action":"timeout"},"error":"no answer: held by a proxy rule","request":{"method":"GET","uri":"x"}}`, ""},
		{"proxy rule delays, the API answers 500", `{"host":"a","proxy":true,"proxy_rule":{"action":"pass"},"request":{"method":"GET","uri":"x"},"response":{"status_code":500}}`, "GET a x: HTTP 500"},
		{"proxy rule delays, the client leaves", `{"host":"a","proxy":true,"proxy_rule":{"action":"pass"},"error":"` + proxy.ClientLeft + `","request":{"method":"GET","uri":"x"}}`, ""},
		{"proxy rule delays, no answer", `{"host":"a","proxy":true,"proxy_rule":{"action":"pass"},"error":"refused","request":{"method":"GET","uri":"x"}}`, "GET a x: refused"},
		{"replay, 500", `{"host":"a","replayed_from":"u","request":{"method":"GET","uri":"x"},"response":{"status_code":500}}`, ""},
		{"mock forwarded, 502", `{"host":"a","request":{"method":"GET","uri":"x"},"mock":{"forwarded":{}},"response":{"status_code":502}}`, "GET a x: HTTP 502"},
		{"mock forwarded, no answer", `{"host":"a","request":{"method":"GET","uri":"x"},"mock":{"forwarded":{"error":"timeout"}}}`, "GET a x: timeout"},
	} {
		msg, failed := (&previewMapper{}).Failure([]byte(tt.payload))
		if failed != (tt.want != "") || msg != tt.want {
			t.Errorf("%s: %q %v, want %q", tt.name, msg, failed, tt.want)
		}
	}
}
