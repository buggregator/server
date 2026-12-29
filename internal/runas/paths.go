// Package runas lets a container start as root and serve as a plain user: it
// gives that user access to what the server writes, then drops root. Data
// written by older images, which served as root, keeps working.
package runas

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// EnvUser names the uid (and gid) to serve as. The Docker image sets it;
// empty means the user the process was started with.
const EnvUser = "BUGGREGATOR_USER"

// Files lists what the server uses on disk.
type Files struct {
	DB          string   // database file, "" in memory
	Attachments string   // attachment directory, "" in memory
	ProxyCA     string   // directory of the proxy's CA, "" in memory
	Plugins     string   // directory of the Lua plugins, "" when off
	Socket      string   // MCP socket, "" without one
	Write       []string // must be writable as they are (the temp directory)
	Read        []string // must be readable as they are
	Ports       []int    // ports to listen on
}

// kind says what the server needs of a path and what may be changed to get it.
type kind byte

const (
	own    kind = 'o' // the server's own file or directory: may change owner
	folder kind = 'f' // holds the server's files, maybe others': group access only
	write  kind = 'w' // writable as it is, never changed
	read   kind = 'r' // readable as it is, never changed
)

type target struct {
	kind kind
	path string
}

// eventDir: attachments are stored as {event UUID}/{file}. Anything else in
// the directory is not the server's.
var eventDir = regexp.MustCompile(`^[0-9a-fA-F-]{32,36}$`)

// direct reports whether no part of path is a link. Root must not change what
// a link leads to: uid can put links into its own folders. For a path that
// does not exist yet the nearest existing parent counts.
func direct(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Lstat(abs); err == nil {
			real, err := filepath.EvalSymlinks(abs)
			return err == nil && real == abs
		}
		if abs == filepath.Dir(abs) {
			return false
		}
		abs = filepath.Dir(abs)
	}
}

// fixed reports whether a folder keeps its mode, and a database in it its
// owner: the container's "/", from which root runs programs, and a folder with
// the sticky bit, where the kernel (fs.protected_regular) would let root no
// longer write to a database given to uid.
func fixed(path string, info os.FileInfo) bool {
	abs, err := filepath.Abs(path)
	return err != nil || abs == "/" || info.Mode()&os.ModeSticky != 0
}

// targets lists the paths the server needs, existing ones only. Links are
// left out: what they point to is not the server's to change.
func targets(f Files) []target {
	var out []target
	add := func(k kind, path string) bool {
		info, err := os.Lstat(path)
		if err != nil || k == own && info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if (k == own || k == folder) && !direct(path) || k == folder && fixed(path, info) {
			k = write // usable as it is, or not at all
		}
		out = append(out, target{k, path})
		return true
	}
	each := func(dir string, fn func(e os.DirEntry, path string)) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			fn(e, filepath.Join(dir, e.Name()))
		}
	}
	files := func(dir string) {
		each(dir, func(e os.DirEntry, path string) {
			if e.Type().IsRegular() {
				add(own, path)
			}
		})
	}

	if f.DB != "" {
		dir, k := filepath.Dir(f.DB), own
		add(folder, dir)
		if info, err := os.Stat(dir); err == nil && fixed(dir, info) {
			k = write
		}
		for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
			if !add(k, f.DB+ext) && ext == "" {
				add(write, f.DB) // a link: usable as it is, or not at all
			}
		}
	}
	if f.Attachments != "" {
		if !add(own, f.Attachments) {
			add(write, f.Attachments) // a link: usable as it is, or not at all
		}
		each(f.Attachments, func(e os.DirEntry, path string) {
			if e.IsDir() && (eventDir.MatchString(e.Name()) || e.Name() == "xdebug-traces") {
				add(own, path)
				files(path)
			}
		})
	}
	if f.ProxyCA != "" && add(own, f.ProxyCA) {
		files(f.ProxyCA)
	}
	if f.Plugins != "" {
		// Often a folder of the user's project: its owner stays, and a file
		// closed to the server is no reason to serve as root (the list of
		// plugins says so). Nothing can be changed in one mounted read-only.
		tmp, err := os.CreateTemp(f.Plugins, ".probe-*")
		if err == nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
		if !errors.Is(err, syscall.EROFS) {
			add(folder, f.Plugins)
		}
	}
	if f.Socket != "" {
		add(folder, filepath.Dir(f.Socket))
		add(own, f.Socket)
	}
	for _, p := range f.Write {
		add(write, p)
	}
	for _, p := range f.Read {
		add(read, p)
	}
	return out
}
