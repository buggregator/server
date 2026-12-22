//go:build race

package httpdumps

// The race detector makes the import tests 7 to 20 times slower and roughly
// doubles what they allocate.
const (
	slowdown  = 10
	moreAlloc = 2
)
