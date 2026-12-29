package luaplugins

import (
	"os"
	"path/filepath"
	"strings"
)

// keptIn reports whether files in dir outlive the container the server runs
// in: only on a mount of its own that is no temporary one. mounts is the text
// of /proc/self/mountinfo. nil: not known.
func keptIn(dir, mounts string) *bool {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	// The folder may not be there yet, and a part of its path may be a link.
	for at, rest := dir, ""; ; at, rest = filepath.Dir(at), filepath.Join(filepath.Base(at), rest) {
		if real, err := filepath.EvalSymlinks(at); err == nil {
			dir = filepath.Join(real, rest)
			break
		}
		if at == filepath.Dir(at) {
			break
		}
	}
	var kept *bool
	longest := 0
	for line := range strings.Lines(mounts) {
		// id parent dev root mountpoint options… - fstype source options
		left, right, ok := strings.Cut(line, " - ")
		f, fs := strings.Fields(left), strings.Fields(right)
		if !ok || len(f) < 5 || len(fs) == 0 {
			continue
		}
		point := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(f[4])
		inside := point == "/" || dir == point || strings.HasPrefix(dir, point+"/")
		if !inside || len(point) < longest { // of two on one point the later is on top
			continue
		}
		longest = len(point)
		yes := point != "/" && fs[0] != "tmpfs" && !strings.Contains(f[3], "kubernetes.io~empty-dir")
		kept = &yes
	}
	return kept
}

// kept says whether saved plugins outlive the server's installation.
func (m *Module) kept() *bool {
	if !m.container {
		yes := true
		return &yes
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	return keptIn(m.folder.dir, string(mounts))
}

const notKept = "Plugins are kept inside the container and go away with it (a new image, docker rm, compose recreate, a new pod). To keep them, start it with a volume: -v ./plugins:/plugins -e PLUGINS_DIR=/plugins"
