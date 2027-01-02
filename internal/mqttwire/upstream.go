package mqttwire

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Address is where a broker is.
type Address struct {
	Host string // and port
	TLS  bool
	// URL is what to ask for over WebSocket, "": plain MQTT. Its query may hold a
	// secret: it is for no log and no answer.
	URL string
}

var schemes = map[string]struct {
	port    string
	ws, tls bool
}{
	"mqtt": {port: "1883"}, "tcp": {port: "1883"},
	"mqtts": {port: "8883", tls: true}, "ssl": {port: "8883", tls: true},
	"ws": {port: "80", ws: true}, "wss": {port: "443", ws: true, tls: true},
}

// Upstream reads the address of the broker. A login in it is left out: each
// app signs in for itself.
func Upstream(v string) (Address, error) {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "://") {
		v = "mqtt://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" {
		return Address{}, fmt.Errorf("it must be host:port, mqtt://host:port or ws://host:port/path")
	}
	s, ok := schemes[u.Scheme]
	if !ok {
		return Address{}, fmt.Errorf("%s:// is not supported, only mqtt://, mqtts://, ws:// and wss://", u.Scheme)
	}
	a := Address{Host: net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), s.port)), TLS: s.tls}
	if s.ws {
		if u.Path == "" {
			u.Path = "/mqtt" // where most brokers have it
		}
		u.User, u.Fragment, u.RawFragment = nil, "", ""
		a.URL = u.String()
	}
	return a, nil
}
