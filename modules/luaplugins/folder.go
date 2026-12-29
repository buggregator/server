package luaplugins

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxFile     = 1 << 20
	loadRetry   = time.Minute // after a file could not be read or ran over the caps while loading
	offSuffix   = ".off"      // of a plugin that is turned off
	historyDir  = ".history"
	maxVersions = 10
	versionTime = "20060102T150405.000Z"
)

// pauses follow failures in a row that killed the process: a plugin over its
// caps costs a new process and holds its queue each time. After one more
// failure than there are pauses it is stopped.
var pauses = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

var (
	validName    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	validVersion = regexp.MustCompile(`^\d{8}T\d{6}\.\d{3}Z$`)
)

func checkName(name string) error {
	if name == "try" {
		return errors.New("try is a reserved name")
	}
	if !validName.MatchString(name) {
		return errors.New("a plugin's name has small letters, digits, - and _, at most 64, and begins with a letter or digit")
	}
	return nil
}

// folder is the plugins' directory as last read, reread when a file changes.
type folder struct {
	dir     string
	workers *workers

	reload  sync.Mutex // one reread at a time
	mu      sync.Mutex
	loaded  bool
	dirErr  string
	entries []*entry // sorted by name; an entry never changes, it is replaced
	states  map[string]*state
}

// file is a plugin file on disk.
type file struct {
	name     string
	off      bool
	size     int64
	modified time.Time
}

// entry is one loaded file.
type entry struct {
	file
	source string
	info
	err     string // why the file cannot be used
	retryAt time.Time
	*state
}

// path is where the plugin's file is now.
func (f *folder) path(name string, off bool) string {
	if off {
		name += ".lua" + offSuffix
	} else {
		name += ".lua"
	}
	return filepath.Join(f.dir, name)
}

// state is what happened to a plugin since the server started.
type state struct {
	*lane

	mu            sync.Mutex
	version       file // the fields below the counters are about this one
	taken, failed int
	lastTaken     time.Time
	lastError     *lastError
	kills         int // failures in a row that ended the process
	pausedUntil   time.Time
	stopped       bool
	why           string // of the pause or the stop
}

type lastError struct {
	Message string    `json:"message"`
	At      time.Time `json:"at"`
	Event   string    `json:"event"`
	Via     string    `json:"via"` // viaHTTP or viaPort
}

const (
	viaHTTP = "http"
	viaPort = "port"
)

func newFolder(dir string, w *workers) *folder {
	return &folder{dir: dir, workers: w, states: map[string]*state{}}
}

// scan lists the plugins' files by name; a folder that is not there yet is empty.
func (f *folder) scan() ([]file, error) {
	list, err := os.ReadDir(f.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return nil, err
	}
	found := map[string]file{}
	for _, d := range list {
		full, off := strings.CutSuffix(d.Name(), offSuffix)
		name, ok := strings.CutSuffix(full, ".lua")
		if _, on := found[name]; !ok || strings.HasPrefix(name, ".") || off && on {
			continue
		}
		if i, err := os.Stat(filepath.Join(f.dir, d.Name())); err == nil && i.Mode().IsRegular() {
			found[name] = file{name, off, i.Size(), i.ModTime()}
		}
	}
	out := make([]file, 0, len(found))
	for _, name := range sortedKeys(found) {
		out = append(out, found[name])
	}
	return out, nil
}

// current gives the plugins as the files are now.
func (f *folder) current() ([]*entry, string) {
	files, err := f.scan()
	if entries, dirErr, ok := f.same(files, err); ok {
		return entries, dirErr
	}
	// While one request rereads the folder the others use what was there, so
	// a file that hangs at its start does not hold them.
	if !f.reload.TryLock() {
		f.mu.Lock()
		loaded, entries, dirErr := f.loaded, f.entries, f.dirErr
		f.mu.Unlock()
		if loaded {
			return entries, dirErr
		}
		f.reload.Lock()
	}
	defer f.reload.Unlock()
	return f.reread()
}

// changed rereads the folder after the server's own change of it, so the very
// next request finds the new state whatever else is being read.
func (f *folder) changed() {
	f.reload.Lock()
	defer f.reload.Unlock()
	f.reread()
}

// reread needs the reload lock.
func (f *folder) reread() ([]*entry, string) {
	files, err := f.scan()
	if entries, dirErr, ok := f.same(files, err); ok {
		return entries, dirErr
	}
	f.mu.Lock()
	old := map[string]*entry{}
	for _, e := range f.entries {
		old[e.name] = e
	}
	f.mu.Unlock()
	entries := make([]*entry, len(files))
	for i, now := range files {
		if entries[i] = old[now.name]; entries[i] == nil || entries[i].file != now {
			entries[i] = f.load(now)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded, f.entries, f.dirErr = true, entries, errText(err)
	return f.entries, f.dirErr
}

// same reports whether files is what is loaded, and starts the second try of
// a file whose load failed for a reason that may pass.
func (f *folder) same(files []file, err error) ([]*entry, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.loaded || f.dirErr != errText(err) || !slices.EqualFunc(files, f.entries, func(a file, e *entry) bool { return a == e.file }) {
		return nil, "", false
	}
	for i, e := range f.entries {
		if !e.retryAt.IsZero() && time.Now().After(e.retryAt) {
			f.entries = slices.Clone(f.entries)
			again := *e
			again.retryAt = time.Time{}
			f.entries[i] = &again
			go f.retry(&again)
		}
	}
	return f.entries, f.dirErr, true
}

func (f *folder) retry(old *entry) {
	e := f.load(old.file)
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.Index(f.entries, old); i >= 0 {
		f.entries = slices.Clone(f.entries)
		f.entries[i] = e
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (f *folder) load(now file) *entry {
	e := &entry{file: now, state: f.state(now)}
	var err error
	if e.source, err = readFile(f.path(now.name, now.off)); err != nil {
		e.retryAt = time.Now().Add(loadRetry) // new rights do not change the file
	} else {
		err = checkName(now.name)
	}
	if err != nil {
		e.err = err.Error()
	} else {
		res := f.check(now.name, e.source)
		if res.Info != nil {
			e.info = *res.Info
		} else {
			e.err = res.Error
		}
		if res.capped || res.noTry { // the machine may have been too busy
			e.retryAt = time.Now().Add(loadRetry)
		}
	}
	if e.err != "" {
		slog.Warn("plugins: a file cannot be used", "plugin", now.name, "err", e.err)
	}
	return e
}

// check loads a plugin's text in a process of its own.
func (f *folder) check(name, source string) (res result) {
	err := f.workers.once(func(w *process) { res = w.do(job{Name: name, Source: source}, f.workers.limit) })
	if err != nil {
		return notRun("%v", err)
	}
	return res
}

func readFile(path string) (string, error) {
	if i, err := os.Stat(path); err == nil && i.Size() > maxFile {
		return "", fmt.Errorf("the file is over %d KB", maxFile>>10)
	}
	b, err := os.ReadFile(path)
	return string(b), err
}

// state keeps a plugin's counters over its versions; the rest starts anew.
func (f *folder) state(now file) *state {
	f.mu.Lock()
	s := f.states[now.name]
	if s == nil {
		s = &state{lane: newLane(f.workers)}
		f.states[now.name] = s
	}
	f.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.version != now {
		s.version, s.lastError = now, nil
		s.resume()
	}
	return s
}

func (s *state) resume() { s.kills, s.pausedUntil, s.stopped, s.why = 0, time.Time{}, false, "" }

var errExists = errors.New("a plugin of this name exists; set overwrite to replace it")

// save writes a checked plugin into the folder, turned on. What was there
// goes to the history.
func (f *folder) save(name, source string, overwrite bool) error {
	f.reload.Lock()
	defer f.reload.Unlock()
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		return err
	}
	exists, err := f.keep(name, source, overwrite)
	if err != nil {
		return err
	}
	if exists && !overwrite {
		return errExists
	}
	if err := writeFile(f.path(name, false), source); err != nil {
		return err
	}
	return removeFile(f.path(name, true))
}

// writeFile puts the whole file in place at once: the server never reads half of it.
func writeFile(path, text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // nothing is left there after the rename
	_, err = tmp.WriteString(text)
	if err = errors.Join(err, tmp.Close(), os.Chmod(tmp.Name(), 0o644)); err != nil {
		return err
	}
	return patiently(func() error { return os.Rename(tmp.Name(), path) })
}

// patiently repeats a rename or a remove that Windows refuses while anybody
// has the file open: another request looking at it, an editor, a virus scanner.
func patiently(change func() error) error {
	err := change()
	for i := 0; i < 50 && runtime.GOOS == "windows" && err != nil && !errors.Is(err, fs.ErrNotExist); i++ {
		time.Sleep(20 * time.Millisecond)
		err = change()
	}
	return err
}

func removeFile(path string) error {
	if err := patiently(func() error { return os.Remove(path) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// keep copies the plugin's text into the history, unless replacing says not
// to or it is the same as next. It reports whether there is such a plugin.
func (f *folder) keep(name, next string, replacing bool) (exists bool, err error) {
	for _, off := range []bool{false, true} {
		src, err := os.ReadFile(f.path(name, off))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !replacing || string(src) == next {
			return true, err
		}
		return true, f.remember(name, string(src))
	}
	return false, nil
}

// remember adds a text to the plugin's history.
func (f *folder) remember(name, src string) error {
	dir := filepath.Join(f.dir, historyDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	at := time.Now().UTC()
	for { // two saves within a millisecond
		if _, err := os.Lstat(filepath.Join(dir, at.Format(versionTime)+".lua")); err != nil {
			break
		}
		at = at.Add(time.Millisecond)
	}
	if err := writeFile(filepath.Join(dir, at.Format(versionTime)+".lua"), src); err != nil {
		return err
	}
	for i, v := range f.versions(name) {
		if i >= maxVersions {
			_ = os.Remove(filepath.Join(dir, v.ID+".lua"))
		}
	}
	return nil
}

type version struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// versions lists the earlier texts of a plugin, newest first.
func (f *folder) versions(name string) []version {
	out := []version{}
	list, _ := os.ReadDir(filepath.Join(f.dir, historyDir, name))
	for _, d := range slices.Backward(list) {
		id, ok := strings.CutSuffix(d.Name(), ".lua")
		if at, err := time.Parse(versionTime, id); ok && err == nil {
			out = append(out, version{id, at})
		}
	}
	return out
}

func (f *folder) versionSource(name, id string) (string, error) {
	if !validVersion.MatchString(id) {
		return "", fs.ErrNotExist
	}
	return readFile(filepath.Join(f.dir, historyDir, name, id+".lua"))
}

// turn switches a plugin on or off; on also ends a pause or a stop.
func (f *folder) turn(e *entry, on bool) error {
	f.reload.Lock()
	defer f.reload.Unlock()
	_, gone := os.Lstat(f.path(e.name, e.off))
	_, there := os.Lstat(f.path(e.name, !on))
	if e.off == on && (gone == nil || there != nil) { // else another request has switched it
		// Both files are there: the one that gives way goes to the history.
		if old, err := os.ReadFile(f.path(e.name, !on)); err == nil {
			if err := f.remember(e.name, string(old)); err != nil {
				return err
			}
		}
		if err := patiently(func() error { return os.Rename(f.path(e.name, e.off), f.path(e.name, !on)) }); err != nil {
			return err
		}
	}
	if on {
		e.mu.Lock()
		e.resume()
		e.mu.Unlock()
	}
	return nil
}

func (f *folder) remove(e *entry) error {
	f.reload.Lock()
	defer f.reload.Unlock()
	if _, err := f.keep(e.name, "", true); err != nil {
		return err
	}
	return errors.Join(removeFile(f.path(e.name, false)), removeFile(f.path(e.name, true)))
}

// halted says why the plugin is not run now, and until when; the zero time
// is a stop.
func (e *entry) halted() (why string, until time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.version != e.file || !e.stopped && time.Now().After(e.pausedUntil) {
		return "", time.Time{}
	}
	return e.why, e.pausedUntil
}

// call runs the plugin on a request.
func (e *entry) call(req *request) result { return e.send(job{Request: req}, e.limit) }

// send runs a job of the plugin, unless it is halted; the job waits at most
// wait for others before it.
func (e *entry) send(j job, wait time.Duration) result {
	ready := func() string { why, _ := e.halted(); return why }
	if why := ready(); why != "" {
		return notRun("%s", why)
	}
	j.Name, j.Source = e.name, e.source
	return e.run(j, wait, ready, e.killed)
}

// ok notes a call without an error, with a card or not.
func (e *entry) ok(card bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.version == e.file {
		e.kills = 0
	}
	if card {
		e.taken++
		e.lastTaken = time.Now()
	}
}

// fail notes a failed call; took: the request was the plugin's. event is the
// uuid of the event that holds it, via the way it came.
func (e *entry) fail(res result, took bool, event, via string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if took {
		e.failed++
	}
	if res.noTry || e.version != e.file {
		return
	}
	e.lastError = &lastError{res.Error, time.Now().UTC(), event, via}
}

// killed pauses the plugin after a failure that ended its process, before the
// next event in the queue gets its turn; stops it after too many in a row.
func (e *entry) killed(res result) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.version != e.file {
		return
	}
	if e.kills++; e.kills > len(pauses) {
		e.stopped, e.pausedUntil = true, time.Time{}
		e.why = fmt.Sprintf("stopped after %d failures in a row, the last: %s", e.kills, res.Error)
	} else {
		pause := pauses[e.kills-1]
		e.pausedUntil = time.Now().Add(pause)
		e.why = fmt.Sprintf("paused for %s after a failure (%d in a row): %s", pause, e.kills, res.Error)
	}
	slog.Warn("plugins: a plugin is not run for now", "plugin", e.name, "why", e.why)
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
