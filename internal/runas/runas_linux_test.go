package runas

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const testUID = 10001

// The test binary is its own probe, as the server is.
func TestMain(m *testing.M) {
	if Probe(os.Args, os.Stdin, os.Stdout) {
		return
	}
	os.Exit(m.Run())
}

// tree makes files under a directory every user can enter (t.TempDir is
// closed to others). A path that ends with "/" is a directory.
func tree(t *testing.T, paths ...string) string {
	t.Helper()
	root, err := os.MkdirTemp("", "runas-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		full := filepath.Join(root, p)
		dir := full
		if !strings.HasSuffix(p, "/") {
			dir = filepath.Dir(full)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if dir != full {
			if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

const eventUUID = "0192f5c4-7d1e-7c3a-9b1a-2f6f0c9b4e11"

func TestTargetsLeaveForeignFiles(t *testing.T) {
	root := tree(t, "data/b.db", "data/b.db-wal", "data/notes.txt",
		"files/"+eventUUID+"/a", "files/xdebug-traces/t.xt", "files/photos/me.jpg", "files/readme",
		"ca/proxy-ca.pem", "elsewhere")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "data/b.db-shm")); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range targets(Files{DB: root + "/data/b.db", Attachments: root + "/files", ProxyCA: root + "/ca"}) {
		got = append(got, string(x.kind)+strings.TrimPrefix(x.path, root))
	}
	want := "f/data o/data/b.db o/data/b.db-wal o/files o/files/" + eventUUID + " o/files/" + eventUUID + "/a " +
		"o/files/xdebug-traces o/files/xdebug-traces/t.xt o/ca o/ca/proxy-ca.pem"
	if strings.Join(got, " ") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(got, " "), want)
	}
}

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: CI runs this test binary with sudo")
	}
}

func owner(t *testing.T, path string) (uid, gid uint32) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	return st.Uid, st.Gid
}

func TestPrepareGivesAccess(t *testing.T) {
	needRoot(t)
	root := tree(t, "data/b.db", "data/b.db-wal", "data/notes.txt", "data/files/"+eventUUID+"/a", "ca/proxy-ca.pem")
	if err := os.Chown(root+"/data", 1000, 1000); err != nil {
		t.Fatal(err)
	}
	f := Files{DB: root + "/data/b.db", Attachments: root + "/data/files", ProxyCA: root + "/new/ca", Write: []string{os.TempDir()}}
	if err := prepare(f, testUID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"data/b.db", "data/b.db-wal", "data/files", "data/files/" + eventUUID + "/a", "new/ca"} {
		if uid, _ := owner(t, filepath.Join(root, p)); uid != testUID {
			t.Errorf("%s belongs to %d", p, uid)
		}
	}
	if uid, gid := owner(t, root+"/data"); uid != 1000 || gid != testUID {
		t.Errorf("the data folder belongs to %d:%d, its owner must stay", uid, gid)
	}
	if uid, _ := owner(t, root+"/data/notes.txt"); uid != 0 {
		t.Errorf("a foreign file belongs to %d", uid)
	}
	if no, err := denied(targets(f), testUID); err != nil || len(no) > 0 {
		t.Errorf("still denied: %v, %v", no, err)
	}
}

func TestPrepareLeavesWhatWorks(t *testing.T) {
	needRoot(t)
	root := tree(t, "data/b.db")
	for path, mode := range map[string]os.FileMode{"/data": 0o777, "/data/b.db": 0o666} {
		if err := os.Chmod(root+path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepare(Files{DB: root + "/data/b.db"}, testUID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/data", "/data/b.db"} {
		if uid, gid := owner(t, root+p); uid != 0 || gid != 0 {
			t.Errorf("%s changed to %d:%d", p, uid, gid)
		}
	}
}

func TestPrepareRefuses(t *testing.T) {
	needRoot(t)
	root := tree(t, "secret.yaml", "closed/data/b.db")
	if err := os.Chmod(root+"/closed", 0o700); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]Files{
		"unreadable config file": {Read: []string{root + "/secret.yaml"}},
		"closed parent folder":   {DB: root + "/closed/data/b.db"},
	} {
		if err := prepare(f, testUID); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestPrepareChangesNothingBehindALink(t *testing.T) {
	needRoot(t)
	root := tree(t, "victim/b.db", "data/")
	if err := os.Symlink(root+"/victim", root+"/data/db"); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]Files{
		"database":    {DB: root + "/data/db/b.db"},
		"attachments": {Attachments: root + "/data/db/files"},
	} {
		if err := prepare(f, testUID); err == nil {
			t.Errorf("%s: no error, the server must stay root", name)
		}
	}
	for _, p := range []string{"/victim", "/victim/b.db"} {
		info, err := os.Stat(root + p)
		if err != nil {
			t.Fatal(err)
		}
		if uid, gid := owner(t, root+p); uid != 0 || gid != 0 || info.Mode()&os.ModeSticky != 0 {
			t.Errorf("%s changed: %d:%d %v", p, uid, gid, info.Mode())
		}
	}
	if _, err := os.Stat(root + "/victim/files"); err == nil {
		t.Error("a directory was made behind the link")
	}
}

// Attachments behind a link of a user: root stored them, uid cannot.
func TestPrepareRefusesALinkedAttachmentsDir(t *testing.T) {
	needRoot(t)
	root := tree(t, "real/")
	if err := os.Symlink(root+"/real", root+"/files"); err != nil {
		t.Fatal(err)
	}
	if err := prepare(Files{Attachments: root + "/files"}, testUID); err == nil {
		t.Error("no error, the server must stay root")
	}
	if uid, gid := owner(t, root+"/real"); uid != 0 || gid != 0 {
		t.Errorf("real changed: %d:%d", uid, gid)
	}
}

// Root again (BUGGREGATOR_USER=0, a rollback to an older image) must still
// write to the database uid served. SQLite opens it with O_CREAT, which the
// kernel refuses in a sticky folder (fs.protected_regular).
func TestPrepareLeavesTheDatabaseToRootToo(t *testing.T) {
	needRoot(t)
	root := tree(t, "data/e.db")
	if err := prepare(Files{DB: root + "/data/e.db"}, testUID); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root + "/data")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSticky != 0 {
		t.Errorf("the folder got the sticky bit: %v", info.Mode())
	}
	f, err := os.OpenFile(root+"/data/e.db", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("root cannot write to the database: %v", err)
	}
	f.Close()
}

// A server that stays root must find its files as they were.
func TestPrepareChangesNothingWhenItStaysRoot(t *testing.T) {
	needRoot(t)
	root := tree(t, "data/e.db", "spec.yaml")
	if err := os.Chmod(root+"/spec.yaml", 0o600); err != nil {
		t.Fatal(err)
	}
	f := Files{DB: root + "/data/e.db", Attachments: root + "/new", Read: []string{root + "/spec.yaml"}}
	if err := prepare(f, testUID); err == nil {
		t.Fatal("no error, the server must stay root")
	}
	for _, p := range []string{"/data", "/data/e.db"} {
		if uid, gid := owner(t, root+p); uid != 0 || gid != 0 {
			t.Errorf("%s changed: %d:%d", p, uid, gid)
		}
	}
	if _, err := os.Stat(root + "/new"); err == nil {
		t.Error("a directory was made")
	}
}

// The container's "/" and a sticky folder keep everything as it is.
func TestTargetsInAFixedFolder(t *testing.T) {
	root := tree(t, "e.db", "e.db-wal")
	if err := os.Chmod(root, 0o755|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	got := targets(Files{DB: root + "/e.db"})
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
	for _, x := range append(got, targets(Files{DB: "/e.db"})...) {
		if x.kind != write {
			t.Errorf("%s may be changed: %c", x.path, x.kind)
		}
	}
}

// A plugins folder is the user's: the group gets in, owner and files stay.
func TestPreparePluginsFolder(t *testing.T) {
	needRoot(t)
	root := tree(t, "data/b.db", "plugins/a.lua")
	for p, mode := range map[string]os.FileMode{"/plugins": 0o750, "/plugins/a.lua": 0o644} {
		if err := os.Chmod(root+p, mode); err != nil {
			t.Fatal(err)
		}
	}
	f := Files{DB: root + "/data/b.db", Plugins: root + "/plugins"}
	if err := prepare(f, testUID); err != nil {
		t.Fatal(err)
	}
	if uid, gid := owner(t, root+"/plugins"); uid != 0 || gid != testUID {
		t.Errorf("folder of %d:%d", uid, gid)
	}
	if uid, gid := owner(t, root+"/plugins/a.lua"); uid != 0 || gid != 0 {
		t.Errorf("file of %d:%d", uid, gid)
	}
	f.Plugins = root + "/new/plugins"
	if err := prepare(f, testUID); err != nil {
		t.Fatal(err)
	}
	if uid, _ := owner(t, f.Plugins); uid != testUID {
		t.Errorf("new folder of %d", uid)
	}
}
