package main

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestMain runs the server itself when a test starts this binary as one.
func TestMain(m *testing.M) {
	if os.Getenv("BUGGREGATOR_TEST_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// A start that fails on a busy port must still clean up its temp files. The
// Xdebug trace dir stands for all of them: the VarDumper parser goes the same
// way, but CI embeds a placeholder that cannot run.
func TestBusyPortLeavesNoTempFiles(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { busy.Close() })
	free := "127.0.0.1:0"

	for _, tt := range []struct{ name, http, smtp, want string }{
		{"http", busy.Addr().String(), free, "failed to start HTTP server"},
		{"tcp", free, busy.Addr().String(), "failed to start TCP servers"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			cmd := exec.Command(os.Args[0])
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(),
				"BUGGREGATOR_TEST_MAIN=1", "TMPDIR="+tmp, "TMP="+tmp,
				"CLIENT_SUPPORTED_EVENTS=smtp,xdebug-trace", "UPDATE_CHECK_ENABLED=false", "PROXY_CA_DIR=memory",
				"HTTP_ADDR="+tt.http, "SMTP_ADDR="+tt.smtp, "PROXY_ADDR="+free)
			out, err := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != 1 {
				t.Fatalf("exit code %d (%v), want 1\n%s", code, err, out)
			}
			if !strings.Contains(string(out), tt.want) {
				t.Fatalf("output has no %q:\n%s", tt.want, out)
			}
			left, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range left {
				t.Errorf("left in the temp dir: %s", e.Name())
			}
		})
	}
}
