package app

import (
	"path/filepath"
	"testing"
)

func TestProxyCADir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	t.Setenv("AppData", filepath.Join(home, "cfg"))
	user := proxyCADir("", ":memory:")
	if !filepath.IsAbs(user) || filepath.Base(user) != "proxy-ca" {
		t.Errorf("default = %q", user)
	}
	for _, tt := range []struct{ option, dsn, want string }{
		{"memory", "/data/b.db", ""},
		{"/ca", "/data/b.db", "/ca"},
		{"", "/data/b.db", filepath.Join("/data", "proxy-ca")},
		{"", "file:/data/b.db?_pragma=x", filepath.Join("/data", "proxy-ca")},
		{"", "b.db", "proxy-ca"},
		{"", "file:x?mode=memory", user},
	} {
		if got := proxyCADir(tt.option, tt.dsn); got != tt.want {
			t.Errorf("proxyCADir(%q, %q) = %q, want %q", tt.option, tt.dsn, got, tt.want)
		}
	}
}
