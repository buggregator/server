package mqtt

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"iter"
	"maps"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

const (
	// tieTime is how long after a message its deliveries are looked for.
	tieTime = 60 * time.Second
	// unknownTieTime is the same for a message that was not published through
	// us, of which only the deliveries are seen.
	unknownTieTime = 2 * time.Second
	maxTies        = 50_000
	maxWillDelay   = time.Hour
	maxWill        = 1000 // bytes of its content that are kept
	maxSubs        = 1000 // of one link
	// The broker names a client without a name in its CONNACK. So many packets
	// wait for it.
	maxHeld = 100
	// maxLate is how many updates of stored rows wait for the next batch after
	// one that failed.
	maxLate = 50_000
	// noName begins the name of a client that gave none. All of one host share
	// it, though each connection is a client of its own.
	noName = "(no name) "
)

// caps are how many rows are kept: packets and links of one client, messages
// of one topic.
type caps struct {
	messages, packets, links, clients, topics int

	bytes int64 // of all messages and packets together, 0: no cap
}

// recorder makes rows out of frames. Only the one writer uses it, so it has no
// lock. It holds what the tables of clients and topics have, so that a message
// takes no reading.
type recorder struct {
	project string
	caps    caps
	tx      *sql.Tx // of the batch that is being recorded

	clients map[string]*client
	topics  map[string]*topic
	ties    map[tie]*message
	tieLine []*message          // those of ties, the oldest first
	wills   map[willKey][]*link // that the broker may still send
	broken  []*link             // ended ones among wills
	online  map[*link]bool      // with a client, and not ended

	lastClient, lastLink, lastTopic, lastMessage, lastPacket int64

	// Rows of topics and clients to delete, up to their n. They go in slices, a
	// batch at a time, and their owner may be gone already.
	purges  map[owner]int64
	pace    float64   // of a slice, as a share of the largest
	over    bool      // the last batch has left more than the cap of all
	farOver bool      // by a quarter and more
	debt    int64     // bytes to delete before the next batch
	goneTo  int64     // messages up to this time, in ms, may be deleted
	failed  bool      // the last batch
	cutoff  time.Time // topics and clients silent since before it go, zero: none
	clears  int       // how often all was cleared

	board
	problems
	ears *listeners
	changes
}

// changes are what the tables do not have yet.
type changes struct {
	dirtyClients map[*client]bool
	dirtyLinks   map[*link]bool
	dirtyTopics  map[*topic]bool
	messages     []*message
	packets      []*packet
	updates
	cleared []string // projects whose rows go before anything is written, "": all

	goneClients, goneTopics []int64
	purged                  []owner // those of purges that are done
	aged                    bool    // rows were deleted for their age

	boardChanges
}

// updates are of rows that may be stored already. They outlive a batch that
// failed.
type updates struct {
	acks  []*packet // answered ones
	heard []*message
	subs  []sub
	wills []*link // sent after all else of the link was stored
	cuts  []*packet
}

// owner is a topic or a client with its rows in one table.
type owner struct {
	kind kind
	id   int64
}

type client struct {
	id                       int64
	name                     string
	source                   string // of its last link
	version, login           string
	ws, tls                  bool // as its last link
	live                     int  // links the broker has taken
	since                    time.Time
	broke                    bool
	began                    [3]time.Time // of the last links, the newest first
	links, sent, recv        int64
	refused, breaks, packets int64
	first, last              time.Time
	used                     time.Time    // of its newest row in any table
	open                     int          // links, taken or not
	broken                   []brokenLink // the last ones, for a loop
	gone                     bool         // over the cap: nothing of it is written any more
}

// link is one connection. The front makes it with addr and at, the rest is the
// recorder's.
type link struct {
	addr   string
	at     time.Time
	source string
	ws     bool // over WebSocket
	tls    bool

	// Of Buggregator itself only, and the front's.
	next    *sending // the message that comes
	secret  int      // bytes at the end of CONNECT that nobody is to see
	secrets []string // the same as texts, which the broker may repeat

	held []frame // before the client has a name

	id             int64
	client         *client
	connect        *mqttwire.ConnectInfo // nil: it did not sign in
	version, login string
	keepAlive      uint16
	will           *willKey
	willUntil      time.Time // once it has ended
	willSent       time.Time

	nameless       bool
	ear            string   // its name among the listeners
	sticky         bool     // the broker keeps the session after the end
	rival          *link    // that came with the same name while this one was there
	vanished       *problem // its will, when it broke
	taken, goodbye bool
	session        bool // the broker went on with that of the link before
	willAnyway     bool // a goodbye that asks for the will
	refusal        *uint8
	reason         string // in the words of the broker

	ended   time.Time
	clears  int // of the recorder when it ended
	endedBy string
	last    time.Time
	said    time.Time // the last packet of the app, pings too
	pings   int64
	pinged  time.Time
	ackN    int64
	ackTime time.Duration

	waiting map[ackKey]*packet
	asked   map[uint16][]mqttwire.Filter // SUBSCRIBE without an answer
	filters map[string]sub
	trimmed bool       // those over the cap were deleted since it began, or ended
	long    [2]*packet // the last PUBLISH of each direction, if it was not read whole
}

// ackKey is a PUBLISH that waits for its answer.
type ackKey struct {
	dir mqttwire.Direction
	id  uint16
}

type topic struct {
	id           int64
	name         string
	count, bytes int64
	first, last  time.Time
	used         time.Time // of the newest row that names it, a delivery too
	lastMessage  *message  // its content is gone once it is stored
	retained     keeping
	charts       []*pinned // that it is drawn on, as of this version of the board
	board        int
	wild         [2]bool // whether filters with + or # have it, as of wildAt: of connected clients, of kept sessions
	wildAt       int
	// answered is the newest one that the broker has taken, or that it does not
	// answer. It is the retained one again when the broker refuses the last.
	answered keeping
}

// keeping is what the broker keeps for a topic.
type keeping struct {
	message *message // nil: nothing, or one from before a restart
	id      int64    // of the message, 0: nothing is kept
	by      int64    // the message that made it so, an empty one too
}

// keepingAfter is what is kept once the broker has taken a retained message. An
// empty one says «forget the retained one».
func keepingAfter(m *message) keeping {
	if m.size == 0 {
		return keeping{by: m.id}
	}
	return keeping{message: m, id: m.id, by: m.id}
}

// tie finds the message behind a delivery: same topic, same content.
type tie struct {
	topic *topic
	sum   [sha256.Size]byte // of what is kept
	size  int64
}

// willKey does the same for a will, whose topic may not be there yet.
type willKey struct {
	topic string
	sum   [sha256.Size]byte
	size  int64
}

type message struct {
	id     int64
	topic  *topic
	n      int64
	at     time.Time
	client *client // nil: unknown
	by     string
	qos    uint8
	retain bool
	kind   string
	start  string
	size   int64
	heard  int
	props  string
	body   []byte
	stored bool

	key     tie
	until   time.Time // a delivery after it is of another message
	unsure  bool      // another client published the same
	hearers []*link   // by unknown only: a link gets a message once
	unheard *problem  // nobody was there to hear it
}

type packet struct {
	id, n   int64
	link    *link
	at      time.Time
	dir     mqttwire.Direction
	kind    string
	message *message
	topic   *topic
	qos     uint8
	retain  bool
	again   bool
	size    *int64
	code    *uint8
	ack     *time.Duration
	bad     bool
	unsure  bool
	head    []byte
	info    string
	stored  bool
	number  uint16   // on the wire, of a PUBLISH
	late    *problem // no answer in time
}

type sub struct {
	link    *link
	filter  string
	qos     uint8
	granted *uint8
	at      time.Time
	gone    bool
}

// info is the column info of a packet.
type info struct {
	Note   map[string]any `json:"note,omitempty"`
	Props  map[string]any `json:"props,omitempty"`
	Hidden []string       `json:"hidden,omitempty"`
	Error  string         `json:"error,omitempty"`
}

func (i info) String() string {
	if i.Note == nil && i.Props == nil && i.Hidden == nil && i.Error == "" {
		return ""
	}
	raw, _ := json.Marshal(i)
	return string(raw)
}

func newRecorder(project string, maxMessages int) *recorder {
	r := &recorder{project: project,
		caps:    caps{messages: maxMessages, packets: 5000, links: 200, clients: 2000, topics: 10_000},
		purges:  map[owner]int64{},
		pace:    paceStart,
		ears:    newListeners(),
		clients: map[string]*client{}, topics: map[string]*topic{}, ties: map[tie]*message{}, wills: map[willKey][]*link{}, online: map[*link]bool{}}
	r.dirtyClients, r.dirtyLinks, r.dirtyTopics = map[*client]bool{}, map[*link]bool{}, map[*topic]bool{}
	r.emptyProblems()
	return r
}

// clean makes a text of the wire fit for a column. Long names are cut, and
// stay different.
func clean(s string) string {
	const most = 1000
	if len(s) > most {
		sum := sha256.Sum256([]byte(s))
		s = s[:most] + "…" + hex.EncodeToString(sum[:4])
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// take records a frame. Links that say nothing (a check of the port) leave no
// trace.
func (r *recorder) take(f frame) {
	l := f.link
	if l.client != nil {
		r.row(l, f)
		return
	}
	if f.packet == nil && len(l.held) == 0 {
		return
	}
	l.held = append(l.held, f)
	name, first := "", l.held[0].packet
	if c := first.Connect; first.Type == mqttwire.Connect && first.Err == nil {
		name = c.ClientID
		if name == "" && c.Version == 5 && f.packet != nil && len(l.held) < maxHeld {
			if f.packet.Type != mqttwire.Connack {
				return // the broker is about to name it
			}
			name = f.packet.Props.Text(mqttwire.AssignedClientID)
		}
	}
	if name == "" {
		host, _, err := net.SplitHostPort(l.addr)
		if err != nil {
			host = l.addr
		}
		name, l.nameless = noName+host, true
	}
	r.open(l, clean(name), first)
	held := l.held
	l.held = nil
	for _, f := range held {
		r.row(l, f)
	}
}

// open gives the link its client.
func (r *recorder) open(l *link, name string, first *mqttwire.Packet) {
	c := r.clients[name]
	if c == nil {
		r.lastClient++
		c = &client{id: r.lastClient, name: name, first: l.at, since: l.at, last: l.at}
		r.clients[name] = c
	}
	if c.open > 0 && !l.nameless {
		for o := range r.online {
			if o.client == c {
				o.rival = l
			}
		}
	}
	c.source, c.ws, c.tls = l.source, l.ws, l.tls
	c.links++
	c.open++
	c.began = [3]time.Time{l.at, c.began[0], c.began[1]}
	r.lastLink++
	l.id, l.client, l.last, l.said = r.lastLink, c, l.at, l.at
	if l.ear = name; l.nameless {
		l.ear += "\x00" + strconv.FormatInt(l.id, 10)
	}
	l.waiting, l.asked, l.filters = map[ackKey]*packet{}, map[uint16][]mqttwire.Filter{}, map[string]sub{}
	r.online[l] = true
	if i := first.Connect; first.Type == mqttwire.Connect && i != nil {
		l.connect, l.keepAlive, l.login = i, i.KeepAlive, clean(i.Username)
		l.version = versions[i.Version]
		c.version, c.login = l.version, l.login
		l.sticky = keepsSession(first) && !l.nameless
		if w := i.Will; w != nil {
			l.will = &willKey{w.Topic, sha256.Sum256(w.Content), int64(len(w.Content))}
			r.wills[*l.will] = append(r.wills[*l.will], l)
		}
		l.connect = small(i)
	}
	r.dirtyClients[c], r.dirtyLinks[l] = true, true
}

// small is what is read of a CONNECT later. The link stays for as long as its
// will may come, and the packet may have 1 MB.
func small(i *mqttwire.ConnectInfo) *mqttwire.ConnectInfo {
	c := &mqttwire.ConnectInfo{Clean: i.Clean}
	if w := i.Will; w != nil {
		c.Will = &mqttwire.Will{Topic: w.Topic, Content: bytes.Clone(w.Content[:min(len(w.Content), maxWill)]), QoS: w.QoS, Retain: w.Retain}
		for _, p := range w.Props {
			if p.ID == mqttwire.WillDelay {
				c.Will.Props = mqttwire.Props{p}
			}
		}
	}
	return c
}

func (r *recorder) row(l *link, f frame) {
	if !l.ended.IsZero() && l.clears != r.clears {
		return // it was cleared, and a late answer does not bring it back
	}
	c := l.client
	r.dirtyClients[c], r.dirtyLinks[l] = true, true
	if !l.ended.IsZero() {
		l.trimmed = false // its row may be deleted already, and is written again
	}
	if f.cut {
		if p := l.long[f.dir]; p != nil {
			p.bad = true
			r.cuts = append(r.cuts, p)
		}
		return
	}
	if f.packet == nil {
		r.end(l, f)
		return
	}
	if f.at.After(l.last) {
		l.last = f.at
	}
	if f.packet.Dir == mqttwire.Up && f.at.After(l.said) {
		l.said = f.at
	}
	if f.at.After(c.last) {
		c.last = f.at
	}
	p := f.packet
	if p.Err == nil {
		switch p.Type {
		case mqttwire.Pingreq:
			l.pings++
			l.pinged = f.at
			return
		case mqttwire.Puback, mqttwire.Pubrec:
			r.answered(l, f)
			return
		case mqttwire.Pingresp, mqttwire.Pubrel, mqttwire.Pubcomp:
			return
		}
	}
	row := r.packet(l, f.at, p.Dir, p.Type.String())
	row.head = p.Head
	i := info{Props: props(p.Props), Hidden: p.Hidden}
	if p.Err != nil {
		row.bad, i.Error = true, p.Err.Error()
	}
	if len(p.Codes) == 1 && p.Err == nil {
		row.code = new(p.Codes[0])
		row.bad = *row.code >= 0x80
	}
	switch p.Type {
	case mqttwire.Connect:
		i.Note = connectNote(p.Connect)
	case mqttwire.Connack:
		if p.Err == nil {
			row.bad = p.Codes[0] != 0
			r.connack(l, f, row)
		}
		if f.ours {
			i.Note = map[string]any{"by": "buggregator"}
		}
	case mqttwire.Subscribe, mqttwire.Unsubscribe:
		i.Note = map[string]any{"filters": filtersNote(p)}
		if p.Err == nil {
			r.subscribe(l, f)
		}
	case mqttwire.Suback:
		i.Note = map[string]any{"codes": toInts(p.Codes)}
		if p.Err == nil {
			row.code, row.bad = r.suback(l, f, row)
		}
	case mqttwire.Disconnect:
		if p.Err != nil {
			break
		}
		code := uint8(0)
		if len(p.Codes) > 0 {
			code = p.Codes[0]
		}
		if p.Dir == mqttwire.Up {
			l.goodbye, l.willAnyway, l.refusal = true, code == 4, &code
			if s, ok := p.Props.Num(mqttwire.SessionExpiry); ok && s == 0 {
				l.sticky = false // the other way round is an error
			}
		} else {
			l.refusal, l.reason = &code, p.Props.Text(mqttwire.ReasonString)
		}
	case mqttwire.Publish:
		// A copy: a pointer into the packet would keep its content in memory.
		row.qos, row.retain, row.again, row.size = p.QoS, p.Retain, p.Dup, new(p.ContentSize)
		l.long[p.Dir] = nil
		if p.Partial {
			l.long[p.Dir] = row
		}
		if p.Err != nil {
			if p.Topic != "" {
				i.Note = map[string]any{"topic": clean(p.Topic)}
			}
			row.size = nil
			break
		}
		r.publish(l, f, row)
	}
	row.info = i.String()
}

func (r *recorder) packet(l *link, at time.Time, dir mqttwire.Direction, kind string) *packet {
	r.lastPacket++
	l.client.packets++
	l.client.use(at)
	p := &packet{id: r.lastPacket, n: l.client.packets, link: l, at: at, dir: dir, kind: kind}
	r.packets = append(r.packets, p)
	return p
}

func (r *recorder) connack(l *link, f frame, row *packet) {
	p := f.packet
	if code := p.Codes[0]; code != 0 {
		l.client.refused++
		l.refusal, l.reason = &code, p.Props.Text(mqttwire.ReasonString)
		by := "broker"
		if f.ours {
			by = "buggregator"
		}
		r.refused(row, code, by, l.reason, "")
		return
	}
	if s, ok := p.Props.Num(mqttwire.ServerKeepAlive); ok {
		l.keepAlive = uint16(s)
	}
	if s, ok := p.Props.Num(mqttwire.SessionExpiry); ok && !l.nameless {
		l.sticky = s > 0 // the word of the broker counts
	}
	if l.taken {
		return
	}
	l.taken, l.session = true, p.SessionPresent
	l.client.live++
	l.client.since = f.at
	r.ears.taken(l)
}

func (r *recorder) subscribe(l *link, f frame) {
	for _, s := range f.packet.Filters {
		name := clean(s.Name)
		if f.packet.Type == mqttwire.Unsubscribe {
			delete(l.filters, name)
			r.ears.remove(l, name)
			r.subs = append(r.subs, sub{link: l, filter: name, gone: true})
			continue
		}
		if _, has := l.filters[name]; !has && len(l.filters) >= maxSubs {
			continue
		}
		l.filters[name] = sub{link: l, filter: name, qos: s.QoS, at: f.at}
		r.subs = append(r.subs, l.filters[name])
		r.ears.add(l, name)
	}
	if f.packet.Type == mqttwire.Subscribe && len(l.asked) < maxSubs {
		l.asked[f.packet.ID] = f.packet.Filters
	}
}

// suback returns the first refusal, else no code.
func (r *recorder) suback(l *link, f frame, row *packet) (code *uint8, bad bool) {
	asked := l.asked[f.packet.ID]
	delete(l.asked, f.packet.ID)
	for i, granted := range f.packet.Codes {
		if granted >= 0x80 {
			l.client.refused++
			if !bad {
				code, bad = &granted, true
			}
		}
		if i >= len(asked) {
			continue
		}
		name := clean(asked[i].Name)
		if granted >= 0x80 {
			r.ears.remove(l, name)
			r.refused(row, granted, "broker", f.packet.Props.Text(mqttwire.ReasonString), name)
		}
		if _, has := l.filters[name]; has {
			l.filters[name] = sub{link: l, filter: name, qos: asked[i].QoS, granted: &granted, at: f.at}
			r.subs = append(r.subs, l.filters[name])
		}
	}
	return code, bad
}

// answered ties PUBACK or PUBREC to its PUBLISH, which went the other way.
func (r *recorder) answered(l *link, f frame) {
	key := ackKey{1 - f.packet.Dir, f.packet.ID}
	p := l.waiting[key]
	if p == nil {
		return
	}
	delete(l.waiting, key)
	took := max(f.at.Sub(p.at), 0)
	code := f.packet.Codes[0]
	p.ack, p.code = &took, &code
	if code >= 0x80 {
		p.bad = true
		by := "broker"
		if p.dir == mqttwire.Down {
			by = "app"
		}
		r.refused(p, code, by, f.packet.Props.Text(mqttwire.ReasonString), "")
	}
	r.answeredLate(p, took)
	if p.dir == mqttwire.Up {
		l.ackN++
		l.ackTime += took
		r.drawDelay(l.client, f.at, took)
		if p.bad {
			l.client.refused++
		}
		if p.retain && p.message != nil {
			r.keep(p.message, !p.bad)
		}
	}
	if p.stored {
		r.acks = append(r.acks, p)
	}
}

// keep is the answer of the broker to a retained message. Others may have come
// since, with an answer or without.
func (r *recorder) keep(m *message, taken bool) {
	t := m.topic
	was := t.retained
	switch {
	case taken:
		if m.id > t.answered.by {
			t.answered = keepingAfter(m)
		}
		if m.id > t.retained.by { // a later one was refused
			t.retained = t.answered
		}
	case t.retained.by == m.id:
		t.retained = t.answered
	}
	if t.retained != was && r.topics[t.name] == t { // not one of before a clearing
		r.dirtyTopics[t] = true
	}
}

func (r *recorder) publish(l *link, f frame, row *packet) {
	p := f.packet
	t := r.topic(p.Topic, f.at)
	key := tie{t, sha256.Sum256(p.Content), p.ContentSize}
	row.topic = t
	if p.QoS > 0 {
		l.waiting[ackKey{p.Dir, p.ID}] = row
		row.number = p.ID
		r.unanswered = append(r.unanswered, row)
	}
	if p.Dir == mqttwire.Down {
		l.client.recv++
		m := r.source(l, f, key)
		row.message, row.unsure = m, m.unsure
		m.heard++
		r.heardAfterAll(l, m)
		if m.stored {
			r.heard = append(r.heard, m)
		}
		return
	}
	l.client.sent++
	before := r.ties[key]
	if before != nil && (before.until.Before(f.at) || r.gone(before)) {
		before = nil
	}
	if p.Dup && before != nil && before.client == l.client {
		row.message = before // the same once more
		return
	}
	m := r.message(f, key, "link", l.client, tieTime)
	if f.sending != nil {
		f.sending.id = m.id
	}
	m.unsure = before != nil && (before.client != l.client || before.unsure)
	row.message = m
	r.checkHeard(row)
	if p.Retain {
		t.retained = keepingAfter(m)
		if p.QoS == 0 {
			t.answered = t.retained
		}
	}
}

// source finds what a broker delivers. It does not say who published it.
func (r *recorder) source(l *link, f frame, key tie) *message {
	p, t := f.packet, key.topic
	if p.Retain {
		if t.retained.message == nil && t.retained.id != 0 {
			r.readRetained(t)
		}
		if k := t.retained.message; k != nil && k.key == key && !r.gone(k) {
			return k
		}
	}
	if m := r.ties[key]; m != nil && !m.until.Before(f.at) && !r.gone(m) && (m.by != "unknown" || !slices.Contains(m.hearers, l)) {
		if m.by == "unknown" {
			m.hearers = append(m.hearers, l)
		}
		return m
	}
	will := willKey{p.Topic, key.sum, key.size}
	if from := r.wills[will]; len(from) > 0 {
		// One that has ended, else one whose end the broker saw first.
		sender := from[0]
		for _, w := range from {
			if !w.ended.IsZero() {
				sender = w
				break
			}
		}
		r.dropWill(sender)
		sender.willSent = f.at
		r.willSeen(sender)
		if !r.dirtyLinks[sender] { // its row may be deleted by now, and must not come back
			r.updates.wills = append(r.updates.wills, sender)
		}
		m := r.message(f, key, "will", sender.client, tieTime)
		m.unsure = sender.ended.IsZero() || len(from) > 1
		return m
	}
	m := r.message(f, key, "unknown", nil, unknownTieTime)
	m.hearers = []*link{l}
	if p.Retain {
		t.retained = keepingAfter(m)
		t.answered = t.retained
	}
	return m
}

// readRetained gets the retained message from before a restart.
func (r *recorder) readRetained(t *topic) {
	if r.tx == nil { // the batch cannot be stored
		return
	}
	id := t.retained.id
	t.retained.id = 0
	m := &message{id: id, topic: t, stored: true}
	var at int64
	var body []byte
	if r.tx.QueryRow(`SELECT n, at, by, size, body FROM mqtt_messages WHERE id = ? AND topic_id = ?`, id, t.id).Scan(&m.n, &at, &m.by, &m.size, &body) != nil {
		return // it is not kept any more
	}
	m.at = fromMillis(at)
	m.key = tie{t, sha256.Sum256(body), m.size}
	t.retained.message, t.retained.id = m, id
}

func (r *recorder) topic(name string, at time.Time) *topic {
	name = clean(name)
	t := r.topics[name]
	if t == nil {
		r.lastTopic++
		t = &topic{id: r.lastTopic, name: name, first: at, last: at}
		r.topics[name] = t
	}
	if at.After(t.used) {
		t.used = at
	}
	r.dirtyTopics[t] = true
	return t
}

func (c *client) use(at time.Time) {
	if at.After(c.used) {
		c.used = at
	}
}

// silentSince is the time of the last packet, pings included, or of the last row.
func (c *client) silentSince() time.Time {
	if c.used.After(c.last) {
		return c.used
	}
	return c.last
}

// gone tells whether the row of a message may be deleted, so that nothing new
// must point to it.
func (r *recorder) gone(m *message) bool {
	return m.stored && (m.at.UnixMilli() <= r.goneTo || m.n <= m.topic.count-int64(r.caps.messages))
}

// message makes a new message, which deliveries are tied to for a while.
func (r *recorder) message(f frame, key tie, by string, from *client, ties time.Duration) *message {
	p, t := f.packet, key.topic
	r.lastMessage++
	t.count++
	t.bytes += p.ContentSize
	if f.at.After(t.last) {
		t.last = f.at
	}
	m := &message{id: r.lastMessage, topic: t, n: t.count, at: f.at, client: from, by: by, qos: p.QoS, retain: p.Retain,
		size: p.ContentSize, body: p.Content, key: key, until: f.at.Add(ties)}
	m.kind, m.start = describe(p.Content, p.ContentSize)
	if pr := props(p.Props); pr != nil {
		raw, _ := json.Marshal(pr)
		m.props = string(raw)
	}
	t.lastMessage = m
	r.messages = append(r.messages, m)
	r.ties[key] = m
	r.tieLine = append(r.tieLine, m)
	r.draw(m)
	return m
}

// end records the end of a connection, and why, as far as it can be told.
func (r *recorder) end(l *link, f frame) {
	c, by := l.client, "network"
	code, reason := l.refusal, l.reason
	switch {
	case l.goodbye:
		by = "app"
	case f.end.stopped:
		by = "buggregator"
	case f.end.reason != "":
		reason = f.end.reason
	case l.refusal != nil, f.end.side == mqttwire.Down:
		by = "broker"
	}
	l.ended, l.endedBy, l.reason, l.refusal = f.at, by, clean(reason), code
	l.clears = r.clears
	c.use(f.at)
	l.trimmed = false // it may be over the cap itself, and could not go before
	c.open--
	delete(r.online, l)
	if l.taken {
		if c.live--; c.live == 0 {
			c.since = f.at
		}
		r.ears.ended(l)
	}
	c.broke = by == "network" || by == "broker"
	if c.broke {
		c.breaks++
	}
	if by != "app" {
		row := r.packet(l, f.at, f.end.side, "closed")
		row.bad, row.code = c.broke, code
		note := map[string]any{"by": by, "reason": nil, "silent_ms": max(f.at.Sub(l.last), 0).Milliseconds()}
		if l.reason != "" {
			note["reason"] = l.reason
		}
		row.info = info{Note: note}.String()
		r.closed(row)
	}
	if l.will == nil {
		return
	}
	if l.goodbye && !l.willAnyway {
		r.dropWill(l)
		return
	}
	var delay uint32
	if l.connect.Will != nil {
		delay, _ = l.connect.Will.Props.Num(mqttwire.WillDelay)
	}
	l.willUntil = f.at.Add(min(time.Duration(delay)*time.Second, maxWillDelay) + tieTime)
	r.broken = append(r.broken, l)
}

func (r *recorder) dropWill(l *link) {
	if l.will == nil {
		return
	}
	left := slices.DeleteFunc(r.wills[*l.will], func(w *link) bool { return w == l })
	if len(left) == 0 {
		delete(r.wills, *l.will)
	} else {
		r.wills[*l.will] = left
	}
}

// forget drops what is too old to be tied to, and what is over the caps.
func (r *recorder) forget(now time.Time) {
	n := 0
	for ; n < len(r.tieLine); n++ {
		m := r.tieLine[n]
		if len(r.tieLine)-n <= maxTies && !m.until.Before(now) {
			break
		}
		if r.ties[m.key] == m {
			delete(r.ties, m.key)
		}
		m.hearers = nil
	}
	clear(r.tieLine[:n])
	r.tieLine = r.tieLine[n:]
	r.broken = slices.DeleteFunc(r.broken, func(l *link) bool {
		if l.willUntil.Before(now) {
			r.dropWill(l)
			return true
		}
		return false
	})

	silent := func(yield func(*client) bool) {
		for _, c := range r.clients {
			if c.open == 0 && !yield(c) {
				return
			}
		}
	}
	topics, moreTopics := r.toDrop(len(r.topics)-r.caps.topics, func(yield func(time.Time) bool) {
		for _, t := range r.topics {
			if !yield(t.used) {
				return
			}
		}
	})
	for _, t := range oldest(maps.Values(r.topics), func(t *topic) time.Time { return t.used }, topics) {
		delete(r.topics, t.name)
		delete(r.dirtyTopics, t)
		r.goneTopics = append(r.goneTopics, t.id)
		r.purges[owner{kindMessages, t.id}] = math.MaxInt64
	}
	clients, moreClients := r.toDrop(len(r.clients)-r.caps.clients, func(yield func(time.Time) bool) {
		for c := range silent {
			if !yield(c.silentSince()) {
				return
			}
		}
	})
	for _, c := range oldest(silent, (*client).silentSince, clients) {
		delete(r.clients, c.name)
		c.gone = true
		r.ears.forget(c.name)
		r.goneClients = append(r.goneClients, c.id)
		r.purgeClient(c.id)
	}
	if !moreTopics && !moreClients {
		r.cutoff = time.Time{}
	}
	r.ears.trim(r.clients, r.caps.clients)
}

// toDrop is how many of the longest silent ones go now: those over the cap and
// those silent since before cutoff, which may be more than one batch drops.
func (r *recorder) toDrop(over int, last iter.Seq[time.Time]) (n int, more bool) {
	if !r.cutoff.IsZero() {
		for at := range last {
			if at.Before(r.cutoff) {
				n++
			}
		}
	}
	more = n > dropOwners
	return min(max(n, over, 0), dropOwners), more
}

// clear forgets what is known of a project, "" for all. Who is connected stays,
// with a new id and counters that begin anew.
func (r *recorder) clear(project string) {
	r.cleared = append(r.cleared, project)
	if project != "" && project != r.project {
		return
	}
	r.clears++
	for _, l := range r.broken {
		r.dropWill(l)
	}
	r.broken, r.tieLine = nil, nil
	r.ties, r.topics = map[tie]*message{}, map[string]*topic{}
	r.emptyBoard()
	r.emptyProblems()
	// The subscriptions of who is connected stay, and so do their changes.
	subs := slices.DeleteFunc(r.subs, func(b sub) bool { return !r.online[b.link] })
	r.changes = changes{dirtyClients: map[*client]bool{}, dirtyLinks: map[*link]bool{}, dirtyTopics: map[*topic]bool{}, cleared: r.cleared, updates: updates{subs: subs}}
	for name, c := range r.clients {
		if c.open == 0 {
			delete(r.clients, name)
			c.gone = true
			continue
		}
		r.lastClient++
		c.id = r.lastClient // the old one is purged with its packets
		c.links, c.sent, c.recv, c.refused, c.breaks, c.packets, c.broke = int64(c.open), 0, 0, 0, 0, 0, false
		c.began = [3]time.Time{c.began[0]}
		r.dirtyClients[c] = true
	}
	for l := range r.online {
		r.dirtyLinks[l] = true
	}
}

// oldest returns n of all, the longest silent first.
func oldest[T any](all func(func(T) bool), at func(T) time.Time, n int) []T {
	list := slices.SortedFunc(all, func(a, b T) int { return cmp.Compare(at(a).UnixNano(), at(b).UnixNano()) })
	return list[:min(n, len(list))]
}
