package mcptap

import (
	"os/exec"
	"syscall"
)

// tie makes the program end with us, however we end. Its stdin closes as well,
// but not every program looks at that.
func tie(cmd *exec.Cmd) (release func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return func() {}
}
