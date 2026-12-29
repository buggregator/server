package luaplugins

import "testing"

// Two «off» at once: the second one found the plugin before the first renamed
// it. It must not push the plugin's earlier texts out of the history.
func TestSwitchTwice(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"a.lua": plug(`return {}`)})
	e, err := m.find("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.written(m.folder.turn(e, false)); err != nil {
		t.Fatal(err)
	}
	if err := m.written(m.folder.turn(e, false)); err != nil {
		t.Errorf("the second off: %v", err)
	}
	if v := m.folder.versions("a"); len(v) != 0 {
		t.Errorf("%d versions of a text nobody replaced", len(v))
	}
}
