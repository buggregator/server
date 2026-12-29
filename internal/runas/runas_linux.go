package runas

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// probeArg starts this binary as the probe: see Probe.
const probeArg = "__runas-probe"

// Drop makes the process run as the user of EnvUser. It does nothing when the
// variable is empty or the process is not root. When that user cannot get
// everything the server needs, the process stays root and the log says why:
// stored events matter more than the user.
func Drop(f Files) {
	if os.Getenv(EnvUser) == "" || os.Geteuid() != 0 {
		return
	}
	uid, err := strconv.Atoi(os.Getenv(EnvUser))
	if err != nil || uid < 0 {
		slog.Warn("running as root: "+EnvUser+" is not a numeric user id", "value", os.Getenv(EnvUser))
		return
	}
	if uid == 0 {
		return
	}
	if err := prepare(f, uid); err != nil {
		slog.Warn("running as root: user "+strconv.Itoa(uid)+" cannot be used", "reason", err)
		return
	}
	if err := setUser(uid); err != nil {
		slog.Warn("running as root: cannot change the user", "uid", uid, "err", err)
		return
	}
	slog.Info("running as a non-root user", "uid", uid)
}

// prepare gives uid access to f; an error means it cannot serve.
func prepare(f Files, uid int) error {
	for _, p := range f.Ports {
		if p < unprivilegedPortStart() {
			return fmt.Errorf("port %d is open to root only", p)
		}
	}
	// Can a process of that user be started at all? Before anything changes.
	if _, err := denied(nil, uid); err != nil {
		return fmt.Errorf("cannot start a process: %w", err)
	}
	// Look first. Some targets are never changed: without one of them the server
	// stays root, and then it must find everything as it was.
	missing, err := denied(targets(f), uid)
	if err != nil {
		return err
	}
	for _, t := range missing {
		if t.kind == read || t.kind == write {
			if abs, err := filepath.Abs(t.path); err == nil && abs == "/" {
				return errors.New("its files are in /: keep the database on a volume, DATABASE_DSN=/data/data.db")
			}
			return fmt.Errorf("no access to %s", t.path)
		}
	}

	if f.Attachments != "" {
		if err := makeDir(f.Attachments, uid); err != nil {
			return err
		}
	}
	if f.ProxyCA != "" {
		// Optional: without the directory the CA lives for one run, as for root.
		if err := makeDir(f.ProxyCA, uid); err != nil {
			slog.Warn("the proxy's CA directory cannot be created", "dir", f.ProxyCA, "err", err)
		}
	}
	if f.Plugins != "" {
		if err := makeDir(f.Plugins, uid); err != nil {
			slog.Warn("the plugins folder cannot be created", "dir", f.Plugins, "err", err)
		}
	}
	for _, t := range missing {
		if err := grant(t, uid); err != nil {
			return err
		}
	}
	// Ask again: on some mounts a change succeeds and has no effect.
	if missing, err = denied(targets(f), uid); err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("no access to %s", missing[0].path)
	}
	return nil
}

// makeDir creates a directory of the server's for uid, its parents for all.
func makeDir(dir string, uid int) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if !direct(dir) {
		return fmt.Errorf("%s is behind a link", dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Lchown(dir, uid, uid)
}

// grant gives uid access to t.
func grant(t target, uid int) error {
	switch t.kind {
	case own:
		return os.Lchown(t.path, uid, uid)
	case folder:
		// The owner stays.
		info, err := os.Stat(t.path)
		if err != nil {
			return err
		}
		if err := os.Chown(t.path, -1, uid); err != nil {
			return err
		}
		return os.Chmod(t.path, info.Mode().Perm()|0o070)
	}
	return fmt.Errorf("no access to %s", t.path)
}

// denied returns the targets uid cannot use. A child process running as uid
// answers: the mode bits alone say nothing about read-only and network mounts.
func denied(ts []target, uid int) ([]target, error) {
	var in, out, errOut bytes.Buffer
	for _, t := range ts {
		in.WriteString(string(t.kind) + t.path + "\x00")
	}
	cmd := exec.Command("/proc/self/exe", probeArg)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = &in, &out, &errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w %s", err, strings.TrimSpace(errOut.String()))
	}
	var no []target
	for _, line := range strings.Split(out.String(), "\x00") {
		if line != "" {
			no = append(no, target{kind(line[0]), line[1:]})
		}
	}
	return no, nil
}

// Probe answers for denied and reports whether the process was started for
// that: it reads targets from in and writes back those it cannot use.
func Probe(args []string, in io.Reader, out io.Writer) bool {
	if len(args) != 2 || args[1] != probeArg {
		return false
	}
	raw, _ := io.ReadAll(in)
	for _, line := range strings.Split(string(raw), "\x00") {
		if line == "" {
			continue
		}
		const r, w, x = 4, 2, 1
		mode := uint32(r | w)
		if kind(line[0]) == read {
			mode = r
		}
		if info, err := os.Stat(line[1:]); err != nil {
			mode = r // no way to it: Access fails too
		} else if info.IsDir() {
			mode |= x
		}
		if syscall.Access(line[1:], mode) != nil {
			_, _ = io.WriteString(out, line+"\x00")
		}
	}
	return true
}

func setUser(uid int) error {
	if err := syscall.Setgroups([]int{uid}); err != nil {
		return err
	}
	if err := syscall.Setgid(uid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}

// unprivilegedPortStart is the first port a plain user may listen on: 0 in
// Docker's own networks, 1024 with the host's network and in some clusters.
func unprivilegedPortStart() int {
	raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start")
	if err != nil {
		return 1024
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 1024
	}
	return n
}
