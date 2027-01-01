//go:build !linux

package testport

import "net"

// hold cannot keep a port here and let a test listen on it: the port is only
// free now. The whole suite runs on Linux.
func hold() (addr string, release func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	defer ln.Close()
	return ln.Addr().String(), func() {}, nil
}
