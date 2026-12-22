package vardumper

import (
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWriteParser(t *testing.T) {
	raw := []byte("\x7fELF-or-Mach-O parser bytes\x00\x01\x02")
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	zw.Write(raw)
	zw.Close()

	tests := []struct {
		name string
		in   []byte
	}{
		{"plain bytes are written as they are", raw},
		{"gzipped bytes are unpacked", gz.Bytes()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := writeParser(&out, tt.in); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), raw) {
				t.Fatalf("got %q, want %q", out.Bytes(), raw)
			}
		})
	}

	t.Run("broken gzip fails", func(t *testing.T) {
		var out bytes.Buffer
		if err := writeParser(&out, gz.Bytes()[:len(gz.Bytes())/2]); err == nil {
			t.Fatal("want an error for a truncated gzip stream")
		}
	})
}

// fakeParser answers each line with itself as the value. Some lines make it
// misbehave the way the PHP parser can.
const fakeParser = `#!/bin/sh
while read -r line; do
  case "$line" in
    hang) exec sleep 60 ;;
    die) exit 1 ;;
    last) echo '{"type":"string","value":"last"}'; exit 1 ;;
    fatal) printf '\nFatal error: out of memory\n' ;;
    *) echo "{\"type\":\"string\",\"value\":\"$line\"}" ;;
  esac
done
`

// startFakeParser runs StartPHPProcess on fakeParser with its own temp dir.
func startFakeParser(t *testing.T) (*PHPProcess, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the parser does not run on Windows")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)

	embedded := phpBinary
	phpBinary = []byte(fakeParser)
	t.Cleanup(func() { phpBinary = embedded })

	p, err := StartPHPProcess()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)
	p.interval = 10 * time.Millisecond
	return p, dir
}

func mustParse(t *testing.T, p *PHPProcess, payload string) {
	t.Helper()
	res, err := p.Parse(payload)
	if err != nil {
		t.Fatalf("Parse(%q): %v", payload, err)
	}
	if res.Value != payload {
		t.Fatalf("Parse(%q) = %q", payload, res.Value)
	}
}

func parserFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "vardumper-parser-*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestPHPProcess_RecoversAfterBadDump(t *testing.T) {
	for _, bad := range []string{"hang", "die", "fatal"} {
		t.Run(bad, func(t *testing.T) {
			p, dir := startFakeParser(t)
			mustParse(t, p, "before")

			if bad == "hang" {
				p.timeout = 100 * time.Millisecond
			}
			if _, err := p.Parse(bad); err == nil {
				t.Fatal("want an error")
			}

			p.timeout = parseTimeout
			mustParse(t, p, "after1")
			mustParse(t, p, "after2")
			if files := parserFiles(t, dir); len(files) != 1 {
				t.Fatalf("a restart must reuse the binary, got %v", files)
			}
		})
	}
}

// A parser that does not read its input blocks the write of a payload larger
// than the pipe; the timeout must cover that too.
func TestPHPProcess_TimeoutCoversWrite(t *testing.T) {
	p, _ := startFakeParser(t)
	p.timeout = 100 * time.Millisecond
	if _, err := p.Parse("hang\n" + strings.Repeat("x", 1<<20)); err == nil {
		t.Fatal("want an error")
	}
	p.timeout = parseTimeout
	mustParse(t, p, "after")
}

func TestPHPProcess_DiedBetweenDumpsLosesNothing(t *testing.T) {
	p, dir := startFakeParser(t)
	mustParse(t, p, "last")
	<-p.child.exited

	// The binary may be gone as well: temp dirs get cleaned.
	for _, f := range parserFiles(t, dir) {
		os.Remove(f)
	}
	mustParse(t, p, "next")
}

func TestPHPProcess_RestartsAreRateLimited(t *testing.T) {
	p, _ := startFakeParser(t)
	p.interval = 300 * time.Millisecond
	first := p.startedAt
	_, _ = p.Parse("die")
	mustParse(t, p, "after")
	if gap := p.startedAt.Sub(first); gap < p.interval {
		t.Fatalf("restarted after %s, want at least %s", gap, p.interval)
	}
}

func TestPHPProcess_Stop(t *testing.T) {
	p, dir := startFakeParser(t)
	if files := parserFiles(t, dir); len(files) != 1 {
		t.Fatalf("want the binary in the temp dir, got %v", files)
	}

	// Stop must not wait for the timeout of a hung dump.
	hung := make(chan error, 1)
	go func() {
		_, err := p.Parse("hang")
		hung <- err
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	p.Stop()
	p.Stop() // a second call is harmless
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Stop took %s", d)
	}
	if err := <-hung; !errors.Is(err, errStopped) {
		t.Fatalf("hung Parse returned %v, want %v", err, errStopped)
	}
	if files := parserFiles(t, dir); len(files) != 0 {
		t.Fatalf("left in the temp dir: %v", files)
	}
	if _, err := p.Parse("after"); !errors.Is(err, errStopped) {
		t.Fatalf("Parse after Stop returned %v, want %v", err, errStopped)
	}
}
