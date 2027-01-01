package mqtt

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/storage"
)

func number1(t *testing.T, db *sql.DB, query string, args ...any) (n int64) {
	t.Helper()
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%v in %s", err, query)
	}
	return n
}

func run(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v in %s", err, q)
		}
	}
}

// total is what is kept, and checks that the kept sum is that of the rows.
func total(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	is := number1(t, db, `SELECT (SELECT COALESCE(SUM(`+tables[kindMessages].weight+`), 0) FROM mqtt_messages) + (SELECT COALESCE(SUM(`+tables[kindPackets].weight+`), 0) FROM mqtt_packets)`)
	if kept := number1(t, db, `SELECT bytes FROM mqtt_total`); kept != is {
		t.Errorf("the total is %d, the rows have %d", kept, is)
	}
	return is
}

// publishAt is a message of a link at a time.
func publishAt(l *link, at time.Time, topic string, size int) frame {
	f := text(l, topic, strings.Repeat("x", size))
	f.at, f.packet.Head = at, make([]byte, min(size, 512))
	return f
}

// Messages of all topics and packets of all clients together stay under the
// cap, the oldest go first.
func TestSizeCap(t *testing.T) {
	m := bare(openDB(t), newRecorder("default", 1000))
	m.rec.caps.bytes = 1 << 20
	at := time.Now()
	l := &link{addr: "10.0.0.1:1", at: at}
	m.store([]frame{signIn(l, "a", nil)})
	for i := range 300 {
		at = at.Add(time.Millisecond)
		m.store([]frame{publishAt(l, at, fmt.Sprint("t/", i), 10_000)})
		if got := total(t, m.db); got > 1<<20 {
			t.Fatalf("%d bytes after message %d", got, i)
		}
	}
	messages, packets := number1(t, m.db, `SELECT COUNT(*) FROM mqtt_messages`), number1(t, m.db, `SELECT COUNT(*) FROM mqtt_packets`)
	if messages < 90 || messages > 105 || packets < messages || packets > messages+1 || number1(t, m.db, `SELECT MIN(id) FROM mqtt_messages`) != 301-messages {
		t.Errorf("%d messages, %d packets are left", messages, packets)
	}

	// Packets alone count too.
	for range 50 {
		var list []frame
		for range 100 {
			list = append(list, frame{link: l, at: at, packet: &mqttwire.Packet{Type: mqttwire.Subscribe, Head: make([]byte, 512), Filters: []mqttwire.Filter{{Name: "x"}}}})
		}
		m.store(list)
	}
	if got := total(t, m.db); got > 1<<20 || got < 1<<19 {
		t.Errorf("%d bytes with many packets", got)
	}
	if m.rec.over {
		t.Error("more is to be deleted")
	}

	// A batch that fails changes nothing.
	run(t, m.db, `CREATE TRIGGER broken BEFORE UPDATE ON mqtt_total BEGIN SELECT RAISE(ABORT, 'no'); END`)
	m.queue = batch.New(1, 1, 1, time.Second, func([]frame) {})
	defer m.queue.Close()
	m.store([]frame{publishAt(l, at, "failed", 10_000)})
	run(t, m.db, `DROP TRIGGER broken`)
	total(t, m.db)
	m.store([]frame{publishAt(l, at, "stored", 10_000)})
	total(t, m.db)
}

// A full database under a cap that is lower now: it goes in slices, bounded by
// rows and by bytes, and with no traffic.
func TestLoweredCap(t *testing.T) {
	for name, c := range map[string]struct{ rows, size int }{"many rows": {3*purgeRows - 1000, 10}, "large ones": {3*purgeBytes/maxStored - 100, maxStored}} {
		t.Run(name, func(t *testing.T) {
			db := openDB(t)
			run(t, db, `INSERT INTO mqtt_topics (id, project, name, count, first_at, last_at) VALUES (1, 'default', 't', 1, 1, 1)`,
				fmt.Sprintf(`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < %d)
					INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body) SELECT 1, n, n, 'link', 0, 0, 'bytes', %d, 'x' FROM k`, c.rows, c.size),
				`UPDATE mqtt_total SET bytes = (SELECT SUM(`+tables[kindMessages].weight+`) FROM mqtt_messages)`)
			r := newRecorder("default", 1_000_000)
			r.caps.bytes = 1000
			if err := r.restore(context.Background(), db); err != nil {
				t.Fatal(err)
			}
			if !r.left() {
				t.Fatal("nothing is to be deleted")
			}
			r.pace = 1
			m, before := bare(db, r), int64(c.rows)
			for i := 0; r.left(); i++ {
				m.store([]frame{{at: time.Now()}})
				left := number1(t, db, `SELECT COUNT(*) FROM mqtt_messages`)
				if gone := before - left; gone > purgeRows || gone*int64(c.size) > purgeBytes+maxStored || i > 1000 {
					t.Fatalf("batch %d has deleted %d rows", i, gone)
				}
				before = left
			}
			if got := total(t, db); got > 1000 {
				t.Errorf("%d bytes in the end", got)
			}
		})
	}
}

func TestLoweredCapWithoutTraffic(t *testing.T) {
	db := openDB(t)
	run(t, db, fmt.Sprintf(`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < %d)
		INSERT INTO mqtt_packets (client_id, n, link_id, at, dir, type, head) SELECT 1, n, 1, n, 'up', 'PUBLISH', ZEROBLOB(200) FROM k`, 2*purgeRows),
		`INSERT INTO mqtt_clients (id, project, name, transport, source, since, packets, first_at, last_at) VALUES (1, 'default', 'a', 'tcp', 'app', 1, 1, 1, 1)`,
		`UPDATE mqtt_total SET bytes = (SELECT SUM(`+tables[kindPackets].weight+`) FROM mqtt_packets)`)
	m := New(Config{Addr: "127.0.0.1:0", MaxSizeMB: 1})
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for end := time.Now().Add(20 * time.Second); number1(t, db, `SELECT bytes FROM mqtt_total`) > 1<<20; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it stays over the cap")
		}
	}
	total(t, db)
}

// By age go messages, packets and ended links, then the topics and clients that
// have nothing left. Who is connected stays.
func TestPruneBefore(t *testing.T) {
	pause := storage.BatchPause
	storage.BatchPause = time.Millisecond
	t.Cleanup(func() { storage.BatchPause = pause })
	db := openDB(t)
	m := New(Config{})
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	n := &notices{}
	m.SetBroadcaster(n)
	now := time.Now()
	old := now.Add(-time.Hour)
	gone, both, quiet := &link{addr: "10.0.0.1:1", at: old}, &link{addr: "10.0.0.1:2", at: old}, &link{addr: "10.0.0.1:3", at: old}
	sub := func(l *link) frame {
		return frame{link: l, at: l.at, packet: &mqttwire.Packet{Type: mqttwire.Subscribe, ID: 1, Filters: []mqttwire.Filter{{Name: "x"}}}}
	}
	again := &link{addr: "10.0.0.1:4", at: now}
	list := []frame{signIn(gone, "gone", nil), sub(gone), {link: gone, at: old, end: &ending{}}, signIn(both, "both", nil), sub(both), {link: both, at: old, end: &ending{}},
		signIn(quiet, "quiet", nil), sub(quiet), signIn(again, "both", nil), publishAt(again, now, "kept", 10)}
	for i := range 2*dropOwners + 10 { // more than one batch drops
		list = append(list, publishAt(quiet, old, fmt.Sprint("old/", i), 10))
	}
	list = append(list, publishAt(quiet, old, "kept", 10))
	for _, f := range list {
		m.queue.Put(f, 0, true)
	}
	m.queue.Flush()

	if at, err := m.OldestShare(t.Context(), 0.5); err != nil || at.UnixMilli() != old.UnixMilli() {
		t.Errorf("the oldest half ends at %s, %v", at, err)
	}
	rows := number1(t, db, `SELECT (SELECT COUNT(*) FROM mqtt_messages) + (SELECT COUNT(*) FROM mqtt_packets) + (SELECT COUNT(*) FROM mqtt_links)`)
	got, err := m.PruneBefore(t.Context(), now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// Left: one message, the two packets of the new link, the two open links.
	if int64(got) != rows-5 {
		t.Errorf("%d of %d rows are deleted", got, rows)
	}
	for end := time.Now().Add(20 * time.Second); number1(t, db, `SELECT COUNT(*) FROM mqtt_topics`) > 1 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	for query, want := range map[string]string{
		`SELECT GROUP_CONCAT(name) FROM (SELECT name FROM mqtt_clients ORDER BY name)`: "both,quiet",
		`SELECT GROUP_CONCAT(name) FROM mqtt_topics`:                                   "kept",
		`SELECT COUNT(*) FROM mqtt_messages`:                                           "1",
		`SELECT COUNT(*) FROM mqtt_packets`:                                            "2",
		`SELECT COUNT(*) FROM mqtt_links`:                                              "2",
		`SELECT COUNT(*) FROM mqtt_subs`:                                               "1",
	} {
		var got string
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %s, want %s, %v", query, got, want, err)
		}
	}
	total(t, db)
	for end := time.Now().Add(20 * time.Second); len(n.of(ChangedEvent)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("open pages are not told")
		}
	}
	if got, err := m.PruneBefore(t.Context(), now.Add(-time.Minute)); got != 0 || err != nil {
		t.Errorf("once more: %d, %v", got, err)
	}
}

// Something goes over a cap right after a notice, and nothing comes after it.
func TestLastDropIsTold(t *testing.T) {
	m, n := bare(openDB(t), newRecorder("default", 1000)), &notices{}
	m.cfg.Project = "default"
	m.SetBroadcaster(n)
	m.rec.caps.topics = 1
	m.live.toldAt = time.Now().Add(200*time.Millisecond - droppedEvery)
	l := &link{addr: "10.0.0.1:1", at: time.Now()}
	m.store([]frame{signIn(l, "a", nil), text(l, "one", "1")})
	m.store([]frame{text(l, "two", "1")})
	if len(n.of(ChangedEvent)) != 0 {
		t.Error("told too early")
	}
	for end := time.Now().Add(20 * time.Second); len(n.of(ChangedEvent)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no notice")
		}
	}
}

// A slice is smaller when deleting takes long, and never too small for what came.
func TestPace(t *testing.T) {
	r := newRecorder("default", 10)
	full := func(took time.Duration) int {
		s := r.nextSlice(0)
		s.rows = s.maxRows
		r.paced(s, took)
		return s.maxRows
	}
	for range 10 {
		full(time.Millisecond)
	}
	if got := full(time.Second); got != purgeRows {
		t.Errorf("fast: %d rows", got)
	}
	for range 10 {
		full(time.Second)
	}
	if got := full(time.Second); got != purgeRows/64 {
		t.Errorf("slow: %d rows", got)
	}
	r.packets = make([]*packet, 1000)
	if s := r.nextSlice(10 << 20); s.maxRows != 1000 || s.maxBytes != 10<<20 {
		t.Errorf("slow, with much to store: %+v", s)
	}
}

// The oldest rows are read from indexes, not sorted.
func TestPlans(t *testing.T) {
	db := openDB(t)
	for _, q := range []string{oldestRows, `DELETE FROM mqtt_messages WHERE (at, id) <= (1, 1)`, `DELETE FROM mqtt_packets WHERE (at, id) <= (1, 1)`,
		`SELECT id FROM mqtt_packets WHERE at < 1 ORDER BY at, id LIMIT 1`, `SELECT id FROM mqtt_messages WHERE at < 1 ORDER BY at, id LIMIT 1`} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a, b, c int
			var step string
			if err := rows.Scan(&a, &b, &c, &step); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(step, "TEMP B-TREE") || strings.HasPrefix(step, "SCAN") && !strings.Contains(step, "INDEX") {
				t.Errorf("%s in %s", step, q)
			}
		}
		rows.Close()
	}
}

// Large messages come to a database full of small ones, whose rows free little
// each, near the cap and far over it.
func TestLargeAfterSmall(t *testing.T) {
	for name, limit := range map[string]int64{"at the cap": 16 << 20, "far over it": 2 << 20} {
		t.Run(name, func(t *testing.T) {
			db := openDB(t)
			run(t, db, `INSERT INTO mqtt_clients (id, project, name, transport, source, since, packets, first_at, last_at) VALUES (1, 'default', 'old', 'tcp', 'app', 1, 60000, 1, 1)`,
				`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < 60000)
				INSERT INTO mqtt_packets (client_id, n, link_id, at, dir, type, head) SELECT 1, n, 1, n, 'up', 'PUBLISH', ZEROBLOB(60) FROM k`,
				`UPDATE mqtt_total SET bytes = (SELECT SUM(`+tables[kindPackets].weight+`) FROM mqtt_packets)`)
			r := newRecorder("default", 1000)
			r.caps.bytes = limit
			if err := r.restore(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			m, began := bare(db, r), total(t, db)
			l := &link{addr: "10.0.0.1:1", at: time.Now()}
			m.store([]frame{signIn(l, "a", nil)})
			for i := range 20 {
				var list []frame
				for range 8 {
					list = append(list, publishAt(l, time.Now(), "big", maxStored))
				}
				r.pace = paceMin // deleting is slow
				m.store(list)
				if got := total(t, db); got > max(began, limit)+repayFrom {
					t.Fatalf("%d bytes after batch %d, at first %d", got, i, began)
				}
			}
			if got := total(t, db); got > limit+repayFrom {
				t.Errorf("%d bytes in the end", got)
			}
		})
	}
}

// retainedTalk: a retained message of two hours ago, delivered to sub just now,
// then pruning by an age of one hour.
func retainedTalk(t *testing.T) *sql.DB {
	db := openDB(t)
	m := New(Config{})
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	old, now := time.Now().Add(-2*time.Hour), time.Now()
	p, s := &link{addr: "1:1", at: old}, &link{addr: "1:2", at: now}
	pub, del := publishAt(p, old, "ha/config", 10), publishAt(s, now, "ha/config", 10)
	pub.packet.Retain, del.packet.Retain, del.packet.Dir = true, true, mqttwire.Down
	for _, f := range []frame{signIn(p, "pub", nil), pub, signIn(s, "sub", nil), del} {
		m.queue.Put(f, 0, true)
	}
	m.queue.Flush()
	if _, err := m.PruneBefore(t.Context(), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	m.queue.Flush()
	return db
}

// After a restart new rows take ids that kept packets still point to.
func TestIdsAfterRestart(t *testing.T) {
	db := retainedTalk(t)
	m := New(Config{})
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	x := &link{addr: "1:3", at: time.Now()}
	m.queue.Put(signIn(x, "other", nil), 0, true)
	m.queue.Put(text(x, "door/alarm", "SECOND"), 0, true)
	m.queue.Flush()
	var topic, body string
	if err := db.QueryRow(`SELECT COALESCE(t.name, ''), COALESCE(CAST(m.body AS TEXT), '') FROM mqtt_packets p LEFT JOIN mqtt_topics t ON t.id = p.topic_id
		LEFT JOIN mqtt_messages m ON m.id = p.message_id WHERE p.dir = 'down'`).Scan(&topic, &body); err != nil {
		t.Fatal(err)
	}
	if topic == "door/alarm" || body == "SECOND" {
		t.Errorf("the delivery of ha/config is shown as %q with %q", topic, body)
	}
}

// A packet of just now keeps the name of its topic.
func TestTopicOfFreshPacket(t *testing.T) {
	db := retainedTalk(t)
	if n := number1(t, db, `SELECT COUNT(*) FROM mqtt_packets p JOIN mqtt_topics t ON t.id = p.topic_id WHERE p.dir = 'down'`); n != 1 {
		t.Error("the topic of a packet of just now is gone")
	}
}

// A connection that said nothing for two hours breaks now: how it ended stays.
func TestQuietLinkBrokeNow(t *testing.T) {
	db := openDB(t)
	m := New(Config{})
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	now := time.Now()
	l := &link{addr: "1:1", at: now.Add(-2 * time.Hour)}
	m.queue.Put(signIn(l, "quiet", nil), 0, true)
	m.queue.Put(frame{link: l, at: now, end: &ending{side: mqttwire.Down}}, 0, true)
	m.queue.Flush()
	if _, err := m.PruneBefore(t.Context(), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	m.queue.Flush()
	if c, k, p := number1(t, db, `SELECT COUNT(*) FROM mqtt_clients`), number1(t, db, `SELECT COUNT(*) FROM mqtt_links`), number1(t, db, `SELECT COUNT(*) FROM mqtt_packets`); c != 1 || k != 1 || p != 1 {
		t.Errorf("left: %d clients, %d links, %d packets, want 1 each", c, k, p)
	}
}

// The cap deletes a retained message, a later delivery keeps its content anew.
func TestRetainedAfterCap(t *testing.T) {
	db := openDB(t)
	m := bare(db, newRecorder("default", 1000))
	m.rec.caps.bytes = 1 << 20
	at := time.Now()
	l, s := &link{addr: "1", at: at}, &link{addr: "2", at: at}
	pub := publishAt(l, at, "config", 20)
	pub.packet.Retain = true
	m.store([]frame{signIn(l, "a", nil), pub, signIn(s, "b", nil)})
	for i := range 200 {
		at = at.Add(time.Second)
		m.store([]frame{publishAt(l, at, fmt.Sprint("t/", i), 10_000)})
	}
	del := publishAt(s, at, "config", 20)
	del.packet.Retain, del.packet.Dir = true, mqttwire.Down
	m.store([]frame{del})
	if number1(t, db, `SELECT COUNT(*) FROM mqtt_packets p JOIN mqtt_messages m ON m.id = p.message_id WHERE p.dir = 'down'`) != 1 {
		t.Error("the content of a delivery of just now is not kept")
	}
}
