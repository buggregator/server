package testport

import (
	"errors"
	"net"
	"runtime"
	"syscall"
	"testing"
)

func TestHold(t *testing.T) {
	addr := Hold(t)
	refused := func(when string) {
		t.Helper()
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
		}
		if runtime.GOOS == "linux" && !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("%s: %v, want a refusal", when, err)
		}
	}
	refused("before")
	for range 2 { // listens, stops, listens again
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		ln.Close()
		refused("after")
	}
}

// Nobody who asks for a free port gets a held one.
func TestHold_NotGivenOut(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a port is not held here")
	}
	addr := Hold(t)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	for range 50000 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		got := ln.Addr().String()
		ln.Close()
		if got == addr {
			t.Fatalf("%s was given out", addr)
		}
	}
}
