package mqtt

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"
)

// Notices on the project's channel. No message goes out one by one: at 100 a
// second the page cannot follow.
const (
	TickEvent    = "mqtt.tick"    // clients and topics that have changed
	ChangedEvent = "mqtt.changed" // read the lists again
	StatusEvent  = "mqtt.status"  // the broker is reached, or not any more
)

const (
	tickEvery   = 500 * time.Millisecond
	tickClients = 20
	tickTopics  = 50
	tickStart   = 120 // characters of a content
	// droppedEvery is how often the lists are read again because something went
	// over a cap. With client names at random that is all the time.
	droppedEvery = 5 * time.Second
)

// live tells the open pages what has changed.
type live struct {
	m *Module

	mu              sync.Mutex
	clients, topics map[int64]bool
	more            bool            // than fit into a tick
	projects        map[string]bool // to send ChangedEvent to
	dropped         bool            // something went over a cap, and nobody was told yet
	toldAt          time.Time       // of something dropped
	telling         bool            // the notice of it is on its way
	counted         bool            // the number of problems may have changed
	told            *int            // that number, as the pages have it
	running         bool            // a tick is on its way
	last            time.Time
	closed          bool
	rates, senders  map[int64]*rate // of topics and of clients, by id
}

// rate counts the messages of a topic in steps of 5 s.
type rate struct {
	step  int64
	count [12]int32
}

func rateStep(t time.Time) int64 { return t.Unix() / 5 }

func (r *rate) add(step int64) {
	if step > r.step {
		for s := max(r.step+1, step-int64(len(r.count))+1); s <= step; s++ {
			r.count[s%int64(len(r.count))] = 0
		}
		r.step = step
	}
	if step > r.step-int64(len(r.count)) {
		r.count[step%int64(len(r.count))]++
	}
}

func (r *rate) perMinute(now int64) (n int) {
	for s := max(now, r.step) - int64(len(r.count)) + 1; s <= r.step; s++ {
		n += int(r.count[s%int64(len(r.count))])
	}
	return n
}

// stored takes over what the recorder has just written.
func (l *live) stored(r *recorder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rates == nil || slices.Contains(r.cleared, "") || slices.Contains(r.cleared, r.project) {
		l.rates, l.senders = map[int64]*rate{}, map[int64]*rate{}
	}
	count := func(rates map[int64]*rate, id int64, at time.Time) {
		of := rates[id]
		if of == nil {
			of = &rate{}
			rates[id] = of
		}
		of.add(rateStep(at))
	}
	for _, m := range r.messages {
		count(l.rates, m.topic.id, m.at)
		if m.client != nil {
			count(l.senders, m.client.id, m.at)
		}
	}
	for _, id := range r.goneTopics {
		delete(l.rates, id)
	}
	for _, id := range r.goneClients {
		delete(l.senders, id)
	}
	if l.m.broadcaster == nil || l.closed {
		return
	}
	for _, p := range r.cleared {
		if p == "" {
			p = r.project
		}
		l.change(p)
	}
	l.dropped = l.dropped || r.aged || len(r.goneTopics)+len(r.goneClients) > 0
	if wait := droppedEvery - time.Since(l.toldAt); wait <= 0 {
		l.tellDropped()
	} else if l.dropped && !l.telling {
		// Nothing may be stored any more by then.
		l.telling = true
		time.AfterFunc(wait, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.telling = false
			l.tellDropped()
			l.plan()
		})
	}
	l.counted = l.counted || r.problemNews
	if l.clients == nil {
		l.clients, l.topics = map[int64]bool{}, map[int64]bool{}
	}
	for c := range r.dirtyClients {
		l.more = !put(l.clients, c.id, tickClients) || l.more
	}
	for t := range r.dirtyTopics {
		l.more = !put(l.topics, t.id, tickTopics) || l.more
	}
	l.plan()
}

// tellDropped has the lists read again when something went. l.mu is held.
func (l *live) tellDropped() {
	if l.dropped {
		l.dropped, l.toldAt = false, time.Now()
		l.change(l.m.rec.project)
	}
}

func (l *live) change(project string) {
	if l.projects == nil {
		l.projects = map[string]bool{}
	}
	l.projects[project] = true
}

func put(set map[int64]bool, id int64, most int) bool {
	if !set[id] && len(set) >= most {
		return false
	}
	set[id] = true
	return true
}

// plan sends a tick when it is time and there is something to tell. l.mu is held.
func (l *live) plan() {
	if l.running || l.closed || len(l.clients)+len(l.topics)+len(l.projects) == 0 && !l.counted {
		return
	}
	l.running = true
	time.AfterFunc(max(0, tickEvery-time.Since(l.last)), l.tick)
}

func (l *live) tick() {
	l.mu.Lock()
	clients, topics, more, projects, counted := l.clients, l.topics, l.more, l.projects, l.counted
	l.counted = false
	l.clients, l.topics, l.more, l.projects = map[int64]bool{}, map[int64]bool{}, false, nil
	l.last = time.Now()
	l.mu.Unlock()

	if counted {
		l.tellStatus(true)
	}
	own := l.m.cfg.Project
	for p := range projects {
		l.m.broadcaster.Broadcast("events.project."+p, ChangedEvent, map[string]string{"project": p})
	}
	if !projects[own] && len(clients)+len(topics) > 0 { // else the lists are read again anyway
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		data, err := l.m.tickData(ctx, clients, topics)
		cancel()
		if err == nil { // else the database is closed or busy: the next tick tells
			data["more"] = more
			l.m.broadcaster.Broadcast("events.project."+own, TickEvent, data)
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.running = false
	l.plan()
}

// status tells that the broker is reached now, or is not any more.
func (l *live) status() { l.tellStatus(false) }

// tellStatus with counted: only when there are more or fewer problems.
func (l *live) tellStatus(counted bool) {
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if to := l.m.broadcaster; to != nil && !closed {
		listening, _, _ := l.m.listening()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		data := map[string]any{"upstream": l.m.upstream.json(), "listening": listening, "rules_on": 0}
		if problems, err := l.m.countProblems(ctx); err == nil {
			l.mu.Lock()
			news := l.told == nil || *l.told != problems
			l.told = &problems
			l.mu.Unlock()
			if counted && !news {
				return
			}
			data["problems"] = problems
		} else { // busy: again with the next tick
			if !counted { // the pages have no number then, and get it even if it is the same
				l.mu.Lock()
				l.told = nil
				l.mu.Unlock()
			}
			l.recount()
			if counted {
				return
			}
		}
		to.Broadcast("events.project."+l.m.cfg.Project, StatusEvent, data)
	}
}

// recount has the pages told how many problems there are now.
func (l *live) recount() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m.broadcaster != nil {
		l.counted = true
		l.plan()
	}
}

// boardChanged has the other pages read again what they show.
func (l *live) boardChanged() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m.broadcaster != nil {
		l.change(l.m.cfg.Project)
		l.plan()
	}
}

// loudest puts ids in the order of their messages in the last minute, the most
// first. What is as loud stays as it is.
func (l *live) loudest(clients bool, ids []int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rates := l.rates
	if clients {
		rates = l.senders
	}
	loud := make(map[int64]int, len(ids))
	for _, id := range ids {
		loud[id] = lastMinute(rates[id])
	}
	slices.SortStableFunc(ids, func(a, b int64) int { return cmp.Compare(loud[b], loud[a]) })
}

// perMinute is how many messages a topic got in the last minute.
func (l *live) perMinute(topic int64) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return lastMinute(l.rates[topic])
}

// perMinuteOf is how many a client has sent.
func (l *live) perMinuteOf(client int64) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return lastMinute(l.senders[client])
}

func lastMinute(r *rate) int {
	if r != nil {
		return r.perMinute(rateStep(time.Now()))
	}
	return 0
}

func (l *live) close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}

const (
	checkEvery   = 5 * time.Second
	checkTimeout = 3 * time.Second
)

// upstream is what is known of the broker: from the connections of apps, and
// from a check when somebody asks. Nothing knocks on it while nobody looks.
type upstream struct {
	to      remote
	changed func()

	checking sync.Mutex
	mu       sync.Mutex
	state    string // "": not known yet
	err      string
	at       time.Time
}

func (u *upstream) set(err error) {
	state, text := "answers", ""
	if err != nil {
		state, text = dialState(err), err.Error()
	}
	u.mu.Lock()
	news := state != u.state
	u.state, u.err, u.at = state, text, time.Now()
	u.mu.Unlock()
	if news {
		u.changed()
	}
}

func (u *upstream) check(ctx context.Context) {
	u.checking.Lock()
	defer u.checking.Unlock()
	u.mu.Lock()
	fresh := u.state != "" && time.Since(u.at) < checkEvery
	u.mu.Unlock()
	if fresh {
		return
	}
	c, err := dial(ctx, u.to, checkTimeout)
	if ctx.Err() != nil {
		return // who asked has gone: it says nothing of the broker
	}
	if err == nil {
		c.Close()
	}
	u.set(err)
}

func (u *upstream) json() any {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return map[string]any{"address": u.to.Host, "transport": transport(u.to.URL != ""), "tls": u.to.TLS, "insecure": u.to.tls != nil && u.to.tls.InsecureSkipVerify, "state": orNull(u.state), "error": orNull(u.err), "checked_at": stamp(u.at)}
}
