package mqttwire

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Upstream returns host and port of the broker. A login in the address is
// left out: each app signs in for itself.
func Upstream(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "://") {
		v = "mqtt://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("it must be host:port or mqtt://host:port")
	}
	if u.Scheme != "mqtt" && u.Scheme != "tcp" {
		return "", fmt.Errorf("%s:// is not supported, only mqtt://", u.Scheme)
	}
	port := u.Port()
	if port == "" {
		port = "1883"
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}
