// Package testport gives tests a port nobody else gets. A port that was only
// free a moment ago is not that: tests of other packages run at the same time
// and ask for free ports too.
package testport

import "testing"

// Nobody is an address nobody listens on. Port 1 is never given out as a free
// one.
const Nobody = "127.0.0.1:1"

// Hold returns an address on 127.0.0.1 that is the test's until it ends. The
// test, or a program it starts, may listen on it, stop, and listen again.
// While it does not listen, a connection is refused.
func Hold(t testing.TB) string {
	t.Helper()
	addr, release, err := hold()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return addr
}
