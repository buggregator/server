package mcpdebug

import (
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/module"
)

// Notices on the project's channel, beside the events of the feed.
const (
	CallEvent    = "mcp.call"    // a call began, went on or ended
	ServerEvent  = "mcp.server"  // a server is new, or another state, description or list of one
	ChangedEvent = "mcp.changed" // read the lists again
)

// More calls than liveMost within liveWindow are one ChangedEvent.
const (
	liveWindow = 250 * time.Millisecond
	liveMost   = 50
)

// live tells the open pages about calls.
type live struct {
	to func() module.Broadcaster

	mu      sync.Mutex
	since   time.Time
	sent    int
	pending map[string]bool // projects to send ChangedEvent to
}

func (l *live) calls(list []write) {
	to := l.to()
	if to == nil || len(list) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := time.Now(); now.Sub(l.since) >= liveWindow {
		l.since, l.sent = now, 0
	}
	l.sent += len(list)
	for _, w := range list {
		project := w.call.Project
		if l.sent > liveMost || l.pending[project] {
			l.later(project)
			continue
		}
		data := map[string]any{"call": callJSON(w.call), "run": nil}
		if w.run != nil {
			data["run"] = runJSON(w.run)
		}
		to.Broadcast("events.project."+project, CallEvent, data)
	}
}

func (l *live) server(s *serverRow) {
	if to := l.to(); to != nil {
		to.Broadcast("events.project."+s.Project, ServerEvent, map[string]string{"id": s.ID, "name": s.Name, "state": s.State})
	}
}

func (l *live) changed(projects ...string) {
	if l.to() == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range projects {
		l.later(p)
	}
}

// later sends one ChangedEvent when the window is over. l.mu is held.
func (l *live) later(project string) {
	if l.pending[project] {
		return
	}
	if l.pending == nil {
		l.pending = map[string]bool{}
	}
	l.pending[project] = true
	time.AfterFunc(liveWindow, func() {
		l.mu.Lock()
		delete(l.pending, project)
		l.mu.Unlock()
		if to := l.to(); to != nil {
			to.Broadcast("events.project."+project, ChangedEvent, map[string]string{"project": project})
		}
	})
}
