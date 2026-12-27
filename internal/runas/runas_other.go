//go:build !linux

package runas

import "io"

// Drop does nothing here: only the Linux image starts as root to serve as
// another user.
func Drop(Files) {}

// Probe is the Linux helper process; there is none here.
func Probe([]string, io.Reader, io.Writer) bool { return false }
