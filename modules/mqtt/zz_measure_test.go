package mqtt

// Throwaway: not for a commit. MEASURE=<file of the database> go test -run TestZZMeasure

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/storage"
)

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	return d[min(len(d)-1, int(float64(len(d))*p))].Round(10 * time.Microsecond)
}

func TestZZMeasure(t *testing.T) {
	path := os.Getenv("MEASURE")
	if path == "" {
		t.Skip()
	}
	dsn, fill := "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", int64(3<<30)
	if path == "memory" {
		dsn, fill = ":memory:", 0
	}
	db, err := storage.OpenPooled(dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	_ = db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS zz (id INTEGER PRIMARY KEY, body BLOB)`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for size := int64(0); size < fill; { // as if Sentry had been here for long
		if _, err := db.Exec(`INSERT INTO zz (body) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20000) SELECT randomblob(4000) FROM n`); err != nil {
			t.Fatal(err)
		}
		st, _ := os.Stat(path)
		size = st.Size()
	}
	t.Logf("journal %s, filled in %s", mode, time.Since(start).Round(time.Second))
	migrator := storage.NewMigrator(db)
	_ = (&Module{}).RegisterMigrations(migrator)
	if err := migrator.Run(); err != nil {
		t.Fatal(err)
	}
	b := newBroker(t)
	s := startStand(t, db, b, b.ln.Addr().String())

	talk := func(addr, name string, rate int, long time.Duration, qos byte) (n int, took []time.Duration) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = c.Write(connectBytes(4, name, options{}))
		r := new(mqttwire.Link).Reader(mqttwire.Down, c)
		_, _ = r.Next()
		body := fmt.Sprintf(`{"v":%%d,"pad":"%0200d"}`, 0)
		begin := time.Now()
		for ; time.Since(begin) < long; n++ {
			if rate > 0 {
				time.Sleep(time.Until(begin.Add(time.Duration(n) * time.Second / time.Duration(rate))))
			}
			at := time.Now()
			_, _ = c.Write(publishBytes(4, fmt.Sprintf("m/%d", n%200), fmt.Sprintf(body, n), qos, 7, 0))
			if qos > 0 {
				if _, err := r.Next(); err != nil {
					t.Fatal(err)
				}
				took = append(took, time.Since(at))
			}
		}
		return n, took
	}
	straight := func(name, addr string) {
		for _, rate := range []int{100, 1000} {
			n, took := talk(addr, fmt.Sprint(name, rate), rate, 3*time.Second, 1)
			t.Logf("%s, QoS 1, %d a second: %d, answer median %s p95 %s", name, rate, n/3, pct(took, .5), pct(took, .95))
		}
	}
	straight("direct", b.ln.Addr().String())
	straight("through", s.addr)

	reads := []struct{ name, query string }{
		{"list of clients", "/api/mqtt/clients"}, {"talk, 60 rows", "/api/mqtt/clients/%s/packets"}, {"search in the talk", "/api/mqtt/clients/%s/packets?q=nothing"}, {"one client", "/api/mqtt/clients/%s"}}
	for _, rate := range []int{100, 1000, 3000, 0} {
		ctx, stop := context.WithCancel(context.Background())
		var other []time.Duration
		done := make(chan struct{})
		go func() { // Sentry beside us
			defer close(done)
			for ctx.Err() == nil {
				at := time.Now()
				if _, err := db.Exec(`INSERT INTO zz (body) VALUES (randomblob(4000))`); err != nil {
					t.Error(err)
				}
				other = append(other, time.Since(at))
				time.Sleep(20 * time.Millisecond)
			}
		}()
		var rows [4][]time.Duration
		read := make(chan struct{})
		go func() {
			defer close(read)
			for ctx.Err() == nil {
				for i, q := range reads {
					var id string
					if db.QueryRow(`SELECT id FROM mqtt_clients ORDER BY last_at DESC LIMIT 1`).Scan(&id) != nil {
						continue
					}
					path := q.query
					if i > 0 {
						path = fmt.Sprintf(q.query, id)
					}
					at := time.Now()
					if err := measureGet(s.m, path); err != nil {
						t.Error(err)
					}
					rows[i] = append(rows[i], time.Since(at))
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		before := s.m.queue.Dropped()
		begin := time.Now()
		n, _ := talk(s.addr, fmt.Sprint("load", rate), rate, 7*time.Second, 0)
		took := time.Since(begin)
		s.m.queue.Flush()
		behind := time.Since(begin) - took
		stop()
		<-done
		<-read
		t.Logf("%d a second wanted: %.0f passed on, %d frames not stored, stored %s after; the other writer median %s p95 %s longest %s", rate, float64(n)/took.Seconds(),
			s.m.queue.Dropped()-before, behind.Round(time.Millisecond), pct(other, .5), pct(other, .95), pct(other, 1))
		for i, q := range reads {
			t.Logf("    %s: median %s p95 %s", q.name, pct(rows[i], .5), pct(rows[i], .95))
		}
	}
	for _, q := range []string{`SELECT COUNT(*) FROM mqtt_messages`, `SELECT COUNT(*) FROM mqtt_packets`} {
		t.Log(q, s.rows(q))
	}
}
