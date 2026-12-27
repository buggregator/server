package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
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

// With the module off nobody binds the proxy's port: the server runs though
// that port is taken. With it on, the same start fails.
func TestProxyModuleOffLeavesItsPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { busy.Close() })
	start := func(t *testing.T, httpAddr, modules string) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.Command(os.Args[0], "--proxy-addr", busy.Addr().String())
		cmd.Dir = t.TempDir()
		tmp, out := t.TempDir(), &bytes.Buffer{}
		cmd.Env = append(os.Environ(),
			"BUGGREGATOR_TEST_MAIN=1", "TMPDIR="+tmp, "TMP="+tmp,
			"CLIENT_SUPPORTED_EVENTS="+modules, "UPDATE_CHECK_ENABLED=false", "PROXY_CA_DIR=memory",
			"HTTP_ADDR="+httpAddr)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, out
	}

	t.Run("on", func(t *testing.T) {
		cmd, out := start(t, "127.0.0.1:0", "ray,proxy")
		_ = cmd.Wait()
		if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(out.String(), "failed to start TCP servers") {
			t.Fatalf("exit code %d, want 1 and the proxy's port busy\n%s", code, out)
		}
	})

	t.Run("off", func(t *testing.T) {
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := free.Addr().String()
		free.Close()
		cmd, out := start(t, addr, "ray")
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		defer func() { _ = cmd.Process.Kill(); <-exited }()

		client := &http.Client{Timeout: time.Second}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			select {
			case <-exited:
				t.Fatalf("the server stopped\n%s", out)
			default:
			}
			resp, err := client.Get("http://" + addr + "/api/settings")
			if err != nil {
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), `"proxy"`) {
				t.Errorf("settings name the proxy's port: %s", body)
			}
			time.Sleep(300 * time.Millisecond) // the TCP servers start after HTTP
			select {
			case <-exited:
				t.Fatalf("the server stopped\n%s", out)
			default:
			}
			return
		}
		t.Fatal("the server did not answer in 30 s")
	})
}
