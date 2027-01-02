package mqtt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/mqttwire"
)

func heapMB() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) >> 20
}

// bare is a module without a front and a queue: the test calls store.
func bare(db *sql.DB, r *recorder) *Module {
	m := &Module{db: db, rec: r, feed: &feed{}}
	m.live = &live{m: m}
	return m
}

func signIn(l *link, name string, w *mqttwire.Will) frame {
	return frame{link: l, at: l.at, packet: &mqttwire.Packet{Type: mqttwire.Connect, Connect: &mqttwire.ConnectInfo{Version: 4, ClientID: name, Will: w}}}
}

// Stored contents do not stay in memory with their unanswered packets.
func TestContentsLeaveMemory(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	before := heapMB()
	l := &link{addr: "10.0.0.1:1", at: time.Now()}
	m.store([]frame{signIn(l, "worker", nil)})
	for i := range 60 {
		body := []byte(strings.Repeat(fmt.Sprintf("%08d", i), 32<<10)) // 256 KiB
		m.store([]frame{{link: l, at: l.at, packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Publish, QoS: 1, ID: uint16(i + 1),
			Topic: "jobs", Content: body, ContentSize: int64(len(body))}}})
		if _, err := m.db.Exec(`DELETE FROM mqtt_messages`); err != nil { // the database is in memory too
			t.Fatal(err)
		}
	}
	if got := heapMB() - before; got > 10 {
		t.Errorf("60 stored messages without an answer hold %d MB", got)
	}
	runtime.KeepAlive(m)
}

// A subscription in a batch that fails is written with the next one.
func TestSubscriptionAfterFailedBatch(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{})
	s.m.queue.Flush()
	if _, err := s.db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON mqtt_packets BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	a.subscribe("shop/orders")
	s.m.queue.Flush()
	if _, err := s.db.Exec(`DROP TRIGGER broken`); err != nil {
		t.Fatal(err)
	}
	a.publish("x", "1", 1)
	if got := s.rows(`SELECT filter FROM mqtt_subs`); len(got) != 1 {
		t.Errorf("subscriptions of the connected client: %q", got)
	}
}

// A late will does not write the link of a dropped client again.
func TestLinkOfDroppedClient(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	m.rec.caps.clients = 1
	at := time.Now()
	a, b := &link{addr: "10.0.0.1:1", at: at}, &link{addr: "10.0.0.1:2", at: at.Add(time.Second)}
	m.store([]frame{signIn(a, "a", &mqttwire.Will{Topic: "w", Content: []byte("gone")}), {link: a, at: at, end: &ending{}}})
	m.store([]frame{signIn(b, "b", nil)})
	m.store([]frame{{link: b, at: b.at, packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Publish, Topic: "w", Content: []byte("gone"), ContentSize: 4}}})
	var n int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM mqtt_links WHERE client_id NOT IN (SELECT id FROM mqtt_clients)`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d links without a client, %v", n, err)
	}
}

// Many large messages go in slices, also when nothing else comes, and those
// left over from the last run.
func TestPurgeInSlices(t *testing.T) {
	db := openDB(t)
	fill := func(topic, n int) {
		t.Helper()
		if _, err := db.Exec(`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < ?)
			INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body) SELECT ?, n, 1, 'link', 0, 0, 'bytes', ?, 'x' FROM k`, n, topic, maxStored); err != nil {
			t.Fatal(err)
		}
	}
	count := func(topic int) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM mqtt_messages WHERE topic_id = ?`, topic).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := db.Exec(`INSERT INTO mqtt_topics (id, project, name, count, first_at, last_at) VALUES (1, 'default', 'kept', 300, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	fill(1, 300)
	fill(5, 300) // its topic is gone
	r := newRecorder("default", 10)
	if err := r.restore(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if r.lastTopic != 5 || len(r.purges) != 1 {
		t.Fatalf("last topic %d, to delete %v", r.lastTopic, r.purges)
	}
	r.pace = 1
	m := bare(db, r)
	l := &link{addr: "10.0.0.1:1", at: time.Now()}
	m.store([]frame{signIn(l, "a", nil), {link: l, at: l.at, packet: &mqttwire.Packet{Type: mqttwire.Publish, Topic: "kept", Content: []byte("x"), ContentSize: 1}}})
	const slice = purgeBytes / maxStored
	if kept, gone := count(1), count(5); kept != 301-slice || gone != 300 {
		t.Errorf("after one batch: %d and %d, a slice is %d", kept, gone, slice)
	}
	for i := 0; r.left() && i < 1000; i++ {
		m.store([]frame{{at: l.at}}) // what goOn puts
	}
	if kept, gone := count(1), count(5); kept != 10 || gone != 0 || len(r.purges) != 0 {
		t.Errorf("in the end: %d and %d, to delete %v", kept, gone, r.purges)
	}
}

// The module deletes what the last run left without any traffic.
func TestPurgeGoesOn(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 5500)
		INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body) SELECT 7, n, 1, 'link', 0, 0, 'word', 1, 'x' FROM k`); err != nil {
		t.Fatal(err)
	}
	s := startStand(t, db, nil, "127.0.0.1:1")
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_messages`)
}

// A message that is too long to hold and ends half way is no good one.
func TestLongMessageBreaksOff(t *testing.T) {
	s := newStand(t)
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw := publishBytes(4, "big", strings.Repeat("x", 3<<20), 1, 3, 0)
	_, _ = c.Write(connectBytes(4, "a", options{}))
	_, _ = c.Write(raw[:2<<20])
	_ = c.(*net.TCPConn).CloseWrite() // Close could take back what was sent
	s.until([]string{`1 {"error":"` + mqttwire.ErrCut.Error() + `"}`}, `SELECT bad, info FROM mqtt_packets WHERE type = 'PUBLISH'`)
}

// Clearing shows nothing at once, and deletes the rows in slices.
func TestClearInSlices(t *testing.T) {
	db := openDB(t)
	for _, q := range []string{
		`INSERT INTO mqtt_topics (id, project, name, count, first_at, last_at) VALUES (1, 'default', 'old', 12000, 1, 1)`,
		`INSERT INTO mqtt_clients (id, project, name, transport, source, since, packets, first_at, last_at) VALUES (1, 'default', 'old', 'tcp', 'app', 1, 5000, 1, 1)`,
		`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 6000)
			INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body) SELECT 1, n, 1, 'link', 0, 0, 'word', 1, 'x' FROM k`,
		`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 5000)
			INSERT INTO mqtt_packets (client_id, n, link_id, at, dir, type) SELECT 1, n, 1, 1, 'up', 'PUBLISH' FROM k`,
		`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 200)
			INSERT INTO mqtt_links (id, client_id, addr, transport, connected_at, ended_at, last_packet_at) SELECT n, 1, 'x', 'tcp', 1, 1, 1 FROM k`,
		`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 30)
			INSERT INTO mqtt_subs (link_id, filter, qos, at) SELECT l.id, k.n, 0, 1 FROM mqtt_links l, k`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r := newRecorder("default", 10_000)
	if err := r.restore(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	m := bare(db, r)
	left := func(table string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	m.store([]frame{{at: time.Now(), clear: &clearing{}}})
	if topics, clients, rows := left("mqtt_topics"), left("mqtt_clients"), left("mqtt_messages")+left("mqtt_packets")+left("mqtt_links")+left("mqtt_subs"); topics+clients != 0 || rows < 17_200-purgeRows-30 {
		t.Errorf("at once: %d topics, %d clients, %d rows", topics, clients, rows)
	}
	for i := 0; r.left() && i < 1000; i++ {
		m.store([]frame{{at: time.Now()}})
	}
	if rows := left("mqtt_messages") + left("mqtt_packets") + left("mqtt_links") + left("mqtt_subs"); rows != 0 || len(r.purges) != 0 {
		t.Errorf("in the end: %d rows, to delete %v", rows, r.purges)
	}
}

// An app that leaves right after its message: the answer of the broker comes
// after the end, and counts.
func TestAnswerAfterGoodbye(t *testing.T) {
	s := newStand(t)
	const n = 30
	for i := range n {
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(connectBytes(4, fmt.Sprint("php", i), options{}))
		if _, err := io.ReadFull(c, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(append(publishBytes(4, "orders", fmt.Sprint(i), 1, 7, 0), 0xe0, 0))
		c.Close()
	}
	s.until([]string{fmt.Sprint(n, " ", n)}, `SELECT COUNT(*), COUNT(ack_us) FROM mqtt_packets WHERE type = 'PUBLISH'`)
}

// The same in frames, with no timing in it.
func TestAnswerAfterEnd(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	at := time.Now()
	l := &link{addr: "10.0.0.1:1", at: at}
	m.store([]frame{signIn(l, "a", nil),
		{link: l, at: at, packet: &mqttwire.Packet{Dir: mqttwire.Up, Type: mqttwire.Publish, QoS: 1, ID: 7, Topic: "x", Content: []byte("1"), ContentSize: 1}},
		{link: l, at: at, end: &ending{side: mqttwire.Up}},
		{link: l, at: at.Add(2 * time.Millisecond), packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: 7, Codes: []byte{0}}}})
	var n int
	if err := m.db.QueryRow(`SELECT COUNT(ack_us) FROM mqtt_packets WHERE type = 'PUBLISH'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d answers, %v", n, err)
	}
}

// The record of a message that breaks off is dropped: the one before it stays good.
func TestDroppedMessageBreaksOff(t *testing.T) {
	s := newStand(t)
	record, seen := s.m.front.record, 0
	s.m.front.record = func(f frame) bool {
		if f.packet != nil && f.packet.Type == mqttwire.Publish {
			if seen++; seen == 2 {
				return false
			}
		}
		return record(f)
	}
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw := publishBytes(4, "big", strings.Repeat("x", 3<<20), 0, 0, 0)
	_, _ = c.Write(connectBytes(4, "a", options{}))
	_, _ = c.Write(raw)
	_, _ = c.Write(raw[:2<<20])
	_ = c.(*net.TCPConn).CloseWrite()
	s.until([]string{"PUBLISH 0", "closed 1"}, `SELECT type, bad FROM mqtt_packets WHERE type IN ('PUBLISH', 'closed') ORDER BY id`)
}

// A link that ends when newer ones are there already goes at once.
func TestOldLinkEndsLate(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	m.rec.caps.links = 1
	var links []*link
	for range 3 {
		l := &link{addr: "10.0.0.1:1", at: time.Now()}
		links = append(links, l)
		m.store([]frame{signIn(l, "a", nil)})
	}
	for _, l := range links[:2] { // the second one began over the cap
		m.store([]frame{{link: l, at: l.at, end: &ending{}}})
	}
	var n int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM mqtt_links`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d links, %v", n, err)
	}
}

// Nor does an answer after the end, or a batch that fails, leave one over the cap.
func TestLinksStayUnderTheCap(t *testing.T) {
	for _, how := range []string{"answer after the end", "failed batch"} {
		t.Run(how, func(t *testing.T) {
			m := bare(openDB(t), newRecorder("default", 1000))
			m.queue = batch.New(1, 1, 1, time.Second, func([]frame) {})
			defer m.queue.Close()
			m.rec.caps.links = 1
			var links []*link
			for range 3 {
				l := &link{addr: "10.0.0.1:1", at: time.Now()}
				links = append(links, l)
				m.store([]frame{signIn(l, "a", nil)})
			}
			exec := func(query string) {
				t.Helper()
				if _, err := m.db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			ends := func(l *link) []frame { return []frame{{link: l, at: l.at, end: &ending{}}} }
			m.store(ends(links[0]))
			if how == "failed batch" {
				exec(`CREATE TRIGGER broken BEFORE DELETE ON mqtt_links BEGIN SELECT RAISE(ABORT, 'no'); END`)
				m.store(ends(links[1]))
				exec(`DROP TRIGGER broken`)
				m.store([]frame{{at: time.Now()}})
			} else {
				m.store(ends(links[1]))
				m.store([]frame{{link: links[1], at: links[1].at, packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: 7, Codes: []byte{0}}}})
			}
			var n int
			if err := m.db.QueryRow(`SELECT COUNT(*) FROM mqtt_links`).Scan(&n); err != nil || n != 1 {
				t.Errorf("%d links, %v", n, err)
			}
		})
	}
}

func text(l *link, topic, content string) frame {
	return frame{link: l, at: l.at, packet: &mqttwire.Packet{Dir: mqttwire.Up, Type: mqttwire.Publish, Topic: topic, Content: []byte(content), ContentSize: int64(len(content))}}
}

// An app that is connected when all is cleared, and leaves in the same batch:
// what comes after the clearing stays, and nothing else.
func TestClearWithConnected(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	rows := func(want string) {
		t.Helper()
		var got string
		if err := m.db.QueryRow(`SELECT (SELECT COUNT(*) FROM mqtt_clients) || ' ' || (SELECT COUNT(*) FROM mqtt_links) || ' ' || (SELECT COUNT(*) FROM mqtt_packets)
			|| ' ' || (SELECT COUNT(*) FROM mqtt_messages)`).Scan(&got); err != nil || got != want {
			t.Errorf("clients, links, packets, messages: %s, want %s, %v", got, want, err)
		}
	}
	early, l := &link{addr: "10.0.0.1:1", at: time.Now()}, &link{addr: "10.0.0.1:2", at: time.Now()}
	m.store([]frame{signIn(early, "shop", nil), signIn(l, "shop", nil), text(l, "t", "1"), text(l, "t", "2"), {link: early, at: l.at, end: &ending{}}})
	rows("1 2 5 2")
	c, other := &clearing{}, &link{addr: "10.0.0.2:1", at: time.Now()}
	m.store([]frame{{at: l.at, clear: c}, text(l, "t", "3"), {link: l, at: l.at, end: &ending{}}, signIn(other, "other", nil)})
	if c.err != nil {
		t.Fatal(c.err)
	}
	rows("2 2 3 1")
	// A late answer does not bring back a link that was cleared.
	m.store([]frame{{link: early, at: l.at, packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: 7, Codes: []byte{0}}}})
	rows("2 2 3 1")
}

// The packets of who is connected go in slices too, and do not open any more.
func TestClearOfManyPackets(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	for i := range 4 {
		m.store([]frame{signIn(&link{addr: "10.0.0.1:1", at: time.Now()}, fmt.Sprint("c", i), nil)})
	}
	if _, err := m.db.Exec(`WITH RECURSIVE k(n) AS (SELECT 2 UNION ALL SELECT n + 1 FROM k WHERE n < 3000)
		INSERT INTO mqtt_packets (client_id, n, link_id, at, dir, type) SELECT c.id, k.n, 1, 1, 'up', 'PUBLISH' FROM k, mqtt_clients c`); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := m.db.QueryRow(`SELECT MAX(id) FROM mqtt_packets`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	m.store([]frame{{at: time.Now(), clear: &clearing{}}})
	left := func() (n int) {
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM mqtt_packets`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := left(); n < 4*3000-purgeRows {
		t.Errorf("one batch has deleted all but %d", n)
	}
	var open int
	for p := id - 12_000 + 1; p <= id; p += 1000 {
		req := httptest.NewRequest("GET", "/", nil)
		req.SetPathValue("id", fmt.Sprint(p))
		if _, err := m.getPacket(req, nil); !errors.Is(err, sql.ErrNoRows) {
			open++
		}
	}
	if open > 0 {
		t.Errorf("%d cleared packets still open", open)
	}
	for i := 0; m.rec.left() && i < 1000; i++ {
		m.store([]frame{{at: time.Now()}})
	}
	if n := left(); n != 0 {
		t.Errorf("%d packets in the end", n)
	}
}
