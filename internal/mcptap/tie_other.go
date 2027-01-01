//go:build !linux && !windows

package mcptap

import "os/exec"

// tie: here only the closed stdin tells the program that we ended.
func tie(*exec.Cmd) (release func()) { return func() {} }
