package mqtt

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// maxWild is how many different filters with + or # are looked through for a
// topic. With more nobody is said to be missing.
const maxWild = 10_000

// listeners knows who would get a message: the subscriptions of the clients that
// are connected, and of those whose session the broker keeps. A clearing does
// not touch it, the broker knows nothing of that.
type listeners struct {
	clients map[string]*hearing // by name
	exact   map[string]*ears    // by topic
	wild    map[string]*ears    // by filter
	version int                 // of wild, for what a topic remembers
}

// ears counts the clients with a subscription.
type ears struct{ online, kept int }

// hearing is what one client listens to.
type hearing struct {
	filters map[string]bool
	live    int // connections the broker has taken
	kept    bool
}

func newListeners() *listeners {
	return &listeners{clients: map[string]*hearing{}, exact: map[string]*ears{}, wild: map[string]*ears{}}
}

// count changes the numbers of a filter as the client is now.
func (n *listeners) count(h *hearing, filter string, by int) {
	if rest, ok := strings.CutPrefix(filter, "$share/"); ok {
		_, filter, _ = strings.Cut(rest, "/")
	}
	list := n.exact
	if isFilter(filter) {
		list = n.wild
	}
	e := list[filter]
	if e == nil {
		e = &ears{}
		list[filter] = e
	}
	was := [2]bool{e.online > 0, e.kept > 0}
	switch {
	case h.live > 0:
		e.online += by
	case h.kept:
		e.kept += by
	}
	if isFilter(filter) && was != [2]bool{e.online > 0, e.kept > 0} {
		n.version++
	}
	if *e == (ears{}) {
		delete(list, filter)
	}
}

// set changes a client, and the numbers of its filters with it.
func (n *listeners) set(name string, change func(*hearing)) {
	h := n.clients[name]
	if h == nil {
		h = &hearing{filters: map[string]bool{}}
		n.clients[name] = h
	}
	for f := range h.filters {
		n.count(h, f, -1)
	}
	change(h)
	if h.live == 0 && !h.kept {
		delete(n.clients, name)
		return
	}
	for f := range h.filters {
		n.count(h, f, 1)
	}
}

// taken: the broker has signed a client in, and goes on with its session or not.
func (n *listeners) taken(l *link) {
	n.set(l.client.name, func(h *hearing) {
		if !l.session {
			h.filters = map[string]bool{}
		} else if h.live == 0 && !h.kept {
			h.filters["#"] = true // older than what is known of it: it may have asked for anything
		}
		for f := range l.filters { // asked for before the answer
			h.filters[f] = true
		}
		h.live++
	})
}

func (n *listeners) ended(l *link) {
	n.set(l.client.name, func(h *hearing) {
		h.live = max(h.live-1, 0)
		h.kept = l.sticky
	})
}

func (n *listeners) add(l *link, filter string) {
	if h := n.clients[l.client.name]; h != nil && h.live > 0 && !h.filters[filter] && len(h.filters) < maxSubs {
		h.filters[filter] = true
		n.count(h, filter, 1)
	}
}

func (n *listeners) remove(l *link, filter string) {
	if h := n.clients[l.client.name]; h != nil && h.filters[filter] {
		n.count(h, filter, -1)
		delete(h.filters, filter)
	}
}

func (n *listeners) forget(name string) {
	n.set(name, func(h *hearing) { h.live, h.kept = 0, false })
}

// trim forgets kept sessions of clients that are not known any more.
func (n *listeners) trim(known map[string]*client, most int) {
	if len(n.clients) <= len(known)+most {
		return
	}
	for name, h := range n.clients {
		if h.live == 0 && known[name] == nil {
			n.forget(name)
		}
	}
}

// hear tells whether a message reaches anybody. An offline client gets it
// later, but not with QoS 0.
func (n *listeners) hear(t *topic, qos uint8) bool {
	if e := n.exact[t.name]; e != nil && (e.online > 0 || qos > 0) {
		return true
	}
	if len(n.wild) > maxWild {
		return true
	}
	if t.wildAt != n.version+1 {
		t.wildAt, t.wild = n.version+1, [2]bool{}
		for f, e := range n.wild {
			if matches(f, t.name) {
				t.wild[0] = t.wild[0] || e.online > 0
				t.wild[1] = t.wild[1] || e.kept > 0
			}
		}
	}
	return t.wild[0] || qos > 0 && t.wild[1]
}

// keepsSession tells whether the broker goes on with the session after the end.
func keepsSession(p *mqttwire.Packet) bool {
	if p.Connect.Version < 5 {
		return !p.Connect.Clean
	}
	expiry, _ := p.Props.Num(mqttwire.SessionExpiry)
	return expiry > 0
}

// loadSessions reads the sessions a broker behind Buggregator may still have:
// it did not stop with us.
func (r *recorder) loadSessions(ctx context.Context, db querier) error {
	return each(ctx, db, `SELECT c.name, s.filter FROM mqtt_clients c
		JOIN mqtt_links l ON l.client_id = c.id AND l.session IS NOT NULL
			AND l.id >= COALESCE((SELECT id FROM mqtt_links WHERE client_id = c.id AND session = 0 ORDER BY id DESC LIMIT 1), 0)
		JOIN mqtt_subs s ON s.link_id = l.id
		WHERE c.project = ? AND COALESCE(s.granted, 0) < 128
			AND (SELECT clean FROM mqtt_links WHERE client_id = c.id AND session IS NOT NULL ORDER BY id DESC LIMIT 1) = 0`, r.project, func(rows *sql.Rows) error {
		var name, filter string
		if err := rows.Scan(&name, &filter); err != nil {
			return err
		}
		h := r.ears.clients[name]
		if h == nil {
			h = &hearing{filters: map[string]bool{}, kept: true}
			r.ears.clients[name] = h
		}
		if !h.filters[filter] && len(h.filters) < maxSubs {
			h.filters[filter] = true
			r.ears.count(h, filter, 1)
		}
		return nil
	})
}

const (
	maxListeners = 1000 // of one topic
	subsSlice    = 5000 // that are read at once
)

// listenersOf are the clients with a subscription to a topic, the connected
// ones first. Those of earlier connections count while the broker goes on with
// the session, as in subscribers. all is false when there are more.
func (m *Module) listenersOf(ctx context.Context, topic string) (list []any, all bool, err error) {
	// First the subscriptions that fit: they are few, and their clients fewer.
	type asked struct {
		link    int64
		filter  string
		qos     int
		granted sql.NullInt64
		at      int64
	}
	of, links := map[int64][]asked{}, []int64{}
	end, found := time.Now().Add(agentFindTime), 0
	for last, read := (asked{}), subsSlice; read == subsSlice; {
		if all = found < maxListeners && time.Now().Before(end); !all {
			break
		}
		read = 0
		if err := m.query(ctx, func(rows *sql.Rows) error {
			read++
			err := rows.Scan(&last.link, &last.filter, &last.qos, &last.granted, &last.at)
			if covers(last.filter, topic) {
				if len(of[last.link]) == 0 {
					links = append(links, last.link)
				}
				of[last.link] = append(of[last.link], last)
				found++
			}
			return err
		}, `SELECT link_id, filter, qos, granted, at FROM mqtt_subs WHERE (link_id, filter) > (?, ?) ORDER BY link_id, filter LIMIT ?`, last.link, last.filter, subsSlice); err != nil {
			return nil, false, err
		}
		all = true
	}
	type listener struct {
		client, last int64
		online       bool
		json         map[string]any
	}
	type key struct {
		client int64
		filter string
	}
	seen, who := map[key]bool{}, []listener{}
	slices.SortFunc(links, func(a, b int64) int { return cmp.Compare(b, a) }) // the newest of a client first
	for some := range slices.Chunk(links, sliceRows) {
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var link int64
			var l listener
			var name string
			if err := rows.Scan(&link, &l.client, &name, &l.online, &l.last); err != nil {
				return err
			}
			for _, a := range of[link] {
				k := key{l.client, a.filter}
				if seen[k] {
					continue
				}
				seen[k] = true
				code := any(nil)
				if a.granted.Int64 >= 128 {
					code = a.granted.Int64
				}
				l.json = map[string]any{"client": name, "client_id": l.client, "filter": a.filter, "qos": a.qos, "online": l.online, "code": code, "at": stamp(time.UnixMilli(a.at))}
				who = append(who, l)
			}
			return nil
		}, `SELECT l.id, c.id, c.name, c.online, c.last_at FROM mqtt_links l JOIN mqtt_clients c ON c.id = l.client_id
			WHERE l.id IN `+marks(len(some))+` AND l.session IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM mqtt_links n WHERE n.client_id = l.client_id AND n.id > l.id AND n.session = 0) ORDER BY l.id DESC`, anys(some)...); err != nil {
			return nil, false, err
		}
	}
	slices.SortStableFunc(who, func(a, b listener) int {
		if a.online != b.online {
			if a.online {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.last, a.last)
	})
	all = all && len(who) <= maxListeners
	list = []any{}
	for _, l := range who[:min(len(who), maxListeners)] {
		list = append(list, l.json)
	}
	return list, all, nil
}
