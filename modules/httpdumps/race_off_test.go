//go:build !race

package httpdumps

// Factors for the time and memory limits of tests, see race_on_test.go.
const (
	slowdown  = 1
	moreAlloc = 1
)
