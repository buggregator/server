package mqtt

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

func TestMatches(t *testing.T) {
	for _, c := range []struct {
		filter, topic string
		want          bool
	}{
		{"a/b", "a/b", true}, {"a/b", "a/b/c", false}, {"a/b/c", "a/b", false}, {"a", "A", false},
		{"+", "a", true}, {"+", "a/b", false}, {"a/+/c", "a/b/c", true}, {"a/+/c", "a//c", true}, {"a/+", "a", false}, {"a/+", "a/", true},
		{"#", "a/b/c", true}, {"a/#", "a/b/c", true}, {"a/#", "a", true}, {"a/#", "ab", false}, {"+/#", "a", true}, {"a/b/#", "a", false},
		{"/+", "/a", true}, {"+", "/a", false}, {"#", "$SYS/x", false}, {"+/x", "$SYS/x", false}, {"$SYS/#", "$SYS/x", true},
	} {
		if got := matches(c.filter, c.topic); got != c.want {
			t.Errorf("%s has %s: %v", c.filter, c.topic, got)
		}
	}
}

// chartStand is a stand whose messages come at times of the test's choice.
type chartStand struct {
	*stand
	now   int64 // the start of a step of any size
	links map[string]*link
}

func newChartStand(t *testing.T) *chartStand {
	return &chartStand{newStand(t), time.Now().Unix()/60*60 - 60, map[string]*link{}}
}

func (s *chartStand) put(name string, second float64, p *mqttwire.Packet) {
	s.t.Helper()
	at := time.UnixMilli(s.now*1000 + int64(second*1000))
	l := s.links[name]
	if l == nil {
		l = &link{addr: "10.0.0.1:1", at: at, source: sourceApp}
		s.links[name] = l
		s.m.queue.Put(signIn(l, name, nil), 1, true)
	}
	if !s.m.queue.Put(frame{link: l, at: at, packet: p}, 1, true) {
		s.t.Fatal("the queue is full")
	}
}

func (s *chartStand) say(name, topic string, second float64, content string) {
	s.t.Helper()
	s.put(name, second, &mqttwire.Packet{Type: mqttwire.Publish, Topic: topic, Content: []byte(content), ContentSize: int64(len(content))})
}

func (s *chartStand) pin(body string) string {
	s.t.Helper()
	return fmt.Sprint(at(s.call("POST", "charts", body, 200), "id"))
}

// lines are those of a chart up to a second: its mode, and topic and points of
// each, with the seconds of the test.
func (s *chartStand) lines(id, period string, until int64) string {
	s.t.Helper()
	v := s.api("GET", "charts/data?ids="+id+"&range="+period+"&until="+time.Unix(s.now+until, 0).UTC().Format(time.RFC3339), 200)
	c := at(v, "data", 0)
	out := fmt.Sprint(at(c, "mode"), " ", at(c, "step_s"))
	for _, l := range at(c, "lines").([]any) {
		points := at(l, "points").([]any)
		for _, p := range points {
			p.([]any)[0] = p.([]any)[0].(float64) - float64(s.now)
		}
		raw, _ := json.Marshal(points)
		out += fmt.Sprint(" ", at(l, "topic"), strings.ReplaceAll(string(raw), ",null]", "]"))
	}
	if more := at(c, "lines_more"); more != 0. {
		out += fmt.Sprint(" +", more)
	}
	return out
}

func (s *chartStand) want(id, period string, until int64, want string) {
	s.t.Helper()
	if got := s.lines(id, period, until); got != want {
		s.t.Errorf("chart %s, %s up to %d:\n got %s\nwant %s", id, period, until, got, want)
	}
}

func (s *chartStand) climate() {
	s.say("g1", "house/1/climate", -400, `{"t":1,"in":{"door":"open"}}`)
	s.say("g1", "house/1/climate", -30, `{"t":20}`)
	s.say("g1", "house/1/climate", -29.9, `{"t":25}`)
	s.say("g1", "house/1/climate", -29.2, `{"t":"22.5","in":{"door":"closed"}}`)
	s.say("g2", "house/2/climate", -10, `{"t":7}`)
	s.say("g2", "house/2/climate", -9, `{"t":null}`)
	s.say("g2", "house/2/light", -9, `{"t":99}`)
	s.say("g2", "house/2/climate", -8, `not json`)
}

// A chart has the same points whether the messages came before it was pinned or
// after.
func TestCharts_Values(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprint("messages first: ", before), func(t *testing.T) {
			s := newChartStand(t)
			if before {
				s.climate()
			}
			temp := s.pin(`{"topic":"house/+/climate","field":"t"}`)
			door := s.pin(`{"topic":"house/#","field":"in.door"}`)
			line := s.pin(`{"topic":"house/#","field":"in.door","mode":"line"}`)
			one := s.pin(`{"topic":"house/+/climate","field":"t","client":"g2"}`)
			if !before {
				s.climate()
			}
			s.want(temp, "1m", 0, `line 1 house/1/climate[[-400,1,1,1],[-30,22.5,20,25]] house/2/climate[[-10,7,7,7]]`)
			s.want(temp, "1m", -35, `line 1 house/1/climate[[-400,1,1,1]] house/2/climate[]`)
			s.want(temp, "15m", 0, `line 2 house/1/climate[[-400,1,1,1],[-30,22.5,20,25]] house/2/climate[[-10,7,7,7]]`)
			s.want(temp, "1h", 0, `line 6 house/1/climate[[-402,1,1,1],[-30,22.5,20,25]] house/2/climate[[-12,7,7,7]]`)
			s.want(door, "5m", 0, `step 1 house/1/climate[[-400,1,1,1,"open"],[-30,0,0,0,"closed"]]`)
			s.want(line, "1m", 0, `line 1 house/1/climate[[-400,1,1,1,"open"],[-30,0,0,0,"closed"]]`)
			s.want(one, "1m", 0, `line 1 house/2/climate[[-10,7,7,7]]`)
		})
	}
}

func TestCharts_RateAndDelay(t *testing.T) {
	talk := func(s *chartStand) {
		for i := range 10 {
			s.say("a", "x/1", -28+float64(i)/10, "1")
		}
		s.say("b", "x/2", -14, "1")
		s.say("b", "y", -13, "1")
		for i, ms := range []float64{2, 4} {
			id := uint16(i + 1)
			s.put("a", -12, &mqttwire.Packet{Type: mqttwire.Publish, Topic: "y", QoS: 1, ID: id, Content: []byte("1"), ContentSize: 1})
			s.put("a", -12+ms/1000, &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: id, Codes: []uint8{0}})
		}
	}
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprint("messages first: ", before), func(t *testing.T) {
			s := newChartStand(t)
			if before {
				talk(s)
			}
			topics, ofA, delays := s.pin(`{"kind":"rate","topic":"x/+"}`), s.pin(`{"kind":"rate","client":"a"}`), s.pin(`{"kind":"delay","client":"a"}`)
			if !before {
				talk(s)
			}
			s.want(topics, "1m", 0, `line 5 x/1[[-30,2,2,2],[-25,0,0,0],[-20,0,0,0],[-15,0,0,0],[-10,0,0,0],[-5,0,0,0]] x/2[[-15,0.2,0.2,0.2],[-10,0,0,0],[-5,0,0,0]]`)
			s.want(ofA, "1m", -5, `line 5 <nil>[[-30,2,2,2],[-25,0,0,0],[-20,0,0,0],[-15,0.4,0.4,0.4],[-10,0,0,0]]`)
			s.want(delays, "1m", 0, `line 1 <nil>[[-12,3,2,4]]`)
			// The two that are there from the start.
			s.want("1", "1h", 0, `line 6 <nil>[[-30,1.667,1.667,1.667],[-24,0,0,0],[-18,0.333,0.333,0.333],[-12,0.333,0.333,0.333],[-6,0,0,0]]`)
			s.want("2", "1m", 0, `line 1 <nil>[[-12,3,2,4]]`)
			v := s.api("GET", "charts/data?range=1m", 200)
			if got := names(v, "unit"); got != "per_second ms per_second per_second ms" {
				t.Errorf("units: %s", got)
			}
		})
	}
}

func TestCharts_Board(t *testing.T) {
	db := openDB(t)
	b := newBroker(t)
	s := &chartStand{startStand(t, db, b, b.ln.Addr().String()), time.Now().Unix()/60*60 - 60, map[string]*link{}}
	is(t, s.api("GET", "charts", 200), `{"data":[
		{"id":1,"title":null,"kind":"rate","topic":null,"field":null,"client":null,"mode":"auto","place":1},
		{"id":2,"title":null,"kind":"delay","topic":null,"field":null,"client":null,"mode":"auto","place":2}],"meta":{"max":20}}`)
	id := s.pin(`{"title":"Temp","topic":"t","field":"a"}`)
	s.say("x", "t", -10, `{"a":1,"b":2}`)
	s.want(id, "1m", 0, `line 1 t[[-10,1,1,1]]`)
	// A new look keeps the numbers.
	is(t, s.call("PUT", "charts/"+id, `{"mode":"step","title":"T","place":0}`, 200), `{"id":3,"title":"T","kind":"value","topic":"t","field":"a","client":null,"mode":"step","place":0}`)
	s.want(id, "1m", 0, `step 1 t[[-10,1,1,1]]`)
	// Another field brings its own.
	s.call("PUT", "charts/"+id, `{"field":"b"}`, 200)
	s.want(id, "1m", 0, `step 1 t[[-10,2,2,2]]`)
	s.api("DELETE", "charts/1", 200)

	// The next run goes on with it.
	s.stop()
	s.stand, s.links = startStand(t, db, b, b.ln.Addr().String()), map[string]*link{}
	if got := names(s.api("GET", "charts", 200), "id"); got != "3 2" {
		t.Errorf("charts after a restart: %s", got)
	}
	s.say("x", "t", -5, `{"b":3}`)
	s.want(id, "1m", 0, `step 1 t[[-10,2,2,2],[-5,3,3,3]]`)

	s.app(4, "now", options{}).publish("u", "1", 1)
	is(t, s.api("GET", "clients/"+s.id("now"), 200), "1", "client", "per_minute")

	// Clearing takes the numbers, not the charts.
	s.api("DELETE", "messages", 200)
	s.want(id, "1m", 0, `step 1`)
	if got := s.rows(`SELECT (SELECT COUNT(*) FROM mqtt_lines), (SELECT COUNT(*) FROM mqtt_points), (SELECT COUNT(*) FROM mqtt_charts)`)[0]; got != "0 0 2" {
		t.Errorf("lines, points and charts after clearing: %s", got)
	}
	s.say("x", "t", -4, `{"b":4}`)
	s.want(id, "1m", 0, `step 1 t[[-4,4,4,4]]`)
	s.api("DELETE", "charts/"+id, 200)
	if got := s.rows(`SELECT COUNT(*) FROM mqtt_points WHERE line_id NOT IN (SELECT id FROM mqtt_lines)`)[0]; got != "0" {
		t.Errorf("%s points are left of a deleted chart", got)
	}
	if got := s.pin(`{"topic":"t"}`); got != "4" {
		t.Errorf("a new chart has the id %s, which a page may have for the old one", got)
	}
}

func TestCharts_Errors(t *testing.T) {
	s := newChartStand(t)
	for _, body := range []string{``, `{}`, `{"topic":"a/#/b"}`, `{"topic":"a+"}`, `{"topic":"a","kind":"sum"}`, `{"topic":"a","mode":"bars"}`, `{"topic":"a","id":5}`,
		`{"kind":"rate","field":"a"}`, `{"kind":"delay","topic":"a"}`, `{"topic":"a","title":"` + strings.Repeat("x", 201) + `"}`, `{"topic":"` + strings.Repeat("x", 1001) + `"}`} {
		s.call("POST", "charts", body, 400)
	}
	for _, q := range []string{"range=2h", "until=now", "ids=a", "ids=1,,2", "ids=" + strings.Repeat("1,", 20) + "1", "id=1"} {
		s.api("GET", "charts/data?"+q, 400)
	}
	s.call("PUT", "charts/1", `{"kind":"value"}`, 400)
	s.call("PUT", "charts/99", `{"title":"a"}`, 404)
	s.api("DELETE", "charts/99", 404)
	is(t, s.api("GET", "charts/data?ids=99", 200), `[]`, "data")
	for range maxCharts - 2 {
		s.pin(`{"topic":"a"}`)
	}
	is(t, s.call("POST", "charts", `{"topic":"a"}`, 409), `"too_many"`, "kind")
	if got := s.rows(`SELECT COUNT(*) FROM mqtt_charts`)[0]; got != "20" {
		t.Errorf("%s charts", got)
	}
}

func TestCharts_ManyTopics(t *testing.T) {
	s := newChartStand(t)
	id := s.pin(`{"topic":"#","field":"t"}`)
	lines := func() string {
		return s.rows(`SELECT GROUP_CONCAT(topic, '') FROM (SELECT topic FROM mqtt_lines WHERE chart_id = ? ORDER BY topic)`, id)[0]
	}
	for i := range 13 {
		s.say("x", string(rune('a'+i)), float64(-7300+i), `{"t":1}`)
		s.say("x", "no/"+string(rune('a'+i)), -7300, `{"u":1}`)
	}
	if got := lines(); got != "abcdefghij" {
		t.Errorf("lines of %s", got)
	}
	is(t, s.api("GET", "charts/data?ids="+id, 200), "3", "data", 0, "lines_more")
	s.say("x", "a", -200, `{"t":1}`)
	// Those that were silent for two hours make room, the longest silent first.
	s.say("x", "k", -10, `{"t":1}`)
	s.say("x", "z", -10, `{"t":1}`)
	if got := lines(); got != "adefghijkz" {
		t.Errorf("lines of %s", got)
	}
	is(t, s.api("GET", "charts/data?ids="+id, 200), "2", "data", 0, "lines_more")
}

func TestCharts_OldPoints(t *testing.T) {
	s := newChartStand(t)
	id := s.pin(`{"topic":"#"}`)
	s.say("x", "door", -9000, "open") // once, and nothing more
	s.say("x", "n", -9000, "1")
	s.say("x", "n", -3000, "2")
	s.say("x", "n", -60, "3")
	if err := s.m.change(func(r *recorder) error { r.trimmed = time.Time{}; return nil }); err != nil {
		t.Fatal(err)
	}
	rows := s.rows(`SELECT l.topic, p.step, p.at - ?, p.last FROM mqtt_points p JOIN mqtt_lines l ON l.id = p.line_id WHERE l.chart_id = ? ORDER BY 1, 2, 3`, s.now, id)
	if got := strings.Join(rows, ", "); got != "door 6 -9000 1, n 1 -60 3, n 6 -3000 2, n 6 -60 3" {
		t.Errorf("points: %s", got)
	}
	s.want(id, "1m", 0, `step 1 door[[-9000,1,1,1,"open"]] n[[-60,3,3,3]]`)
	// A pause from before the short steps.
	s.want(id, "1m", -2970, `step 6 door[[-9000,1,1,1,"open"]] n[[-3000,2,2,2]]`)
	// By age the line goes with the messages.
	if _, err := s.m.PruneBefore(t.Context(), time.Unix(s.now-8000, 0)); err != nil {
		t.Fatal(err)
	}
	s.want(id, "1m", 0, `line 1 n[[-60,3,3,3]]`)
}

// After a batch that was not stored the board is that of the tables.
func TestCharts_FailedBatch(t *testing.T) {
	s := newChartStand(t)
	id := s.pin(`{"topic":"#"}`)
	s.say("x", "a", -10, "1")
	s.m.queue.Flush()
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER full BEFORE INSERT ON mqtt_points BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	s.say("x", "b", -9, "2")
	s.m.queue.Flush()
	// The change of the board fails with the batch it is in.
	s.say("x", "b", -9, "2")
	if err := s.m.change(func(r *recorder) error {
		_, err := r.tx.Exec(`DELETE FROM mqtt_charts WHERE id = 1`)
		r.unpin(r.chart(1))
		r.plot(r.chart(3), "a", s.now, point{n: 1})
		return err
	}); err == nil {
		t.Error("a change that was not stored has no error")
	}
	exec(`DROP TRIGGER full`)
	s.say("x", "b", -8, "3")
	s.want(id, "1m", 0, `line 1 a[[-10,1,1,1]] b[[-8,3,3,3]]`)
	s.want("1", "1m", 0, `line 5 <nil>[[-10,0.4,0.4,0.4],[-5,0,0,0]]`)
}

// No read and no deletion goes through a whole table.
func TestCharts_Plans(t *testing.T) {
	db := openDB(t)
	for _, query := range []string{
		`SELECT at FROM mqtt_points WHERE line_id = 1 AND step = 1 AND at BETWEEN 1 AND 2 ORDER BY at`,
		`SELECT MIN(at) FROM mqtt_points WHERE line_id = 1 AND step = 6`,
		`DELETE FROM mqtt_points WHERE line_id = 1 AND step = 1 AND at < 5`,
		`SELECT at / 1000, COUNT(*) FROM mqtt_messages WHERE at >= 1 AND at < 2 AND id <= 5 AND +topic_id IN (SELECT id FROM mqtt_topics) GROUP BY 1 ORDER BY 1`,
		`SELECT at / 1000, AVG(ack_us) FROM mqtt_packets WHERE dir = 'up' AND ack_us IS NOT NULL AND id <= 1 AND at >= 1 AND at < 2 AND +client_id IN (SELECT id FROM mqtt_clients) GROUP BY 1`,
		`SELECT at / 1000, COUNT(*) FROM mqtt_messages WHERE topic_id = 1 AND n > 0 AND id <= 1 AND at >= 1 GROUP BY 1 ORDER BY 1`,
		`SELECT at / 1000, COUNT(*) FROM mqtt_packets WHERE client_id = 1 AND n > 0 AND id <= 1 AND +at >= 1 GROUP BY 1 ORDER BY 1`,
	} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN ` + query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(detail, "SCAN") {
				t.Errorf("%s: %s", query, detail)
			}
		}
		rows.Close()
	}
}

// A rate of all topics must not be lower than it was: a busy topic keeps only
// its newest messages, a quiet one all of them.
func TestCharts_NewRateOfAllOverTheCap(t *testing.T) {
	s := newChartStand(t)
	if err := s.m.change(func(r *recorder) error { r.caps.messages = 20; return nil }); err != nil {
		t.Fatal(err)
	}
	for i := range 300 { // 10 a second and 1 a second, for 30 s
		s.say("a", "busy", -30+float64(i)/10, fmt.Sprint(i))
		if i%10 == 0 {
			s.say("a", "quiet", -30+float64(i)/10, fmt.Sprint(i))
		}
	}
	s.m.queue.Flush()
	id := s.pin(`{"kind":"rate"}`)
	points := func(id string) map[any]any {
		list := map[any]any{}
		lines := at(s.api("GET", "charts/data?ids="+id+"&range=1m&until="+time.Unix(s.now, 0).UTC().Format(time.RFC3339), 200), "data", 0, "lines").([]any)
		for _, l := range lines {
			for _, p := range at(l, "points").([]any) {
				list[at(p, 0)] = at(p, 1)
			}
		}
		return list
	}
	all := points("1") // there from the start
	if len(all) != 6 {
		t.Fatalf("the chart of the start has %v", all)
	}
	for second, v := range points(id) {
		if v != all[second] {
			t.Errorf("at %v: %v a second, it was %v", second, v, all[second])
		}
	}
}

// What was cleared does not come back: its rows are still there for a while.
func TestCharts_PinnedAfterClearing(t *testing.T) {
	s := newChartStand(t)
	for i := range 9000 {
		s.say("a", fmt.Sprint("t/", i%30), -30+float64(i)/300, strings.Repeat("x", 3000)+fmt.Sprint(i))
		if i%500 == 0 {
			s.m.queue.Flush()
		}
	}
	s.api("DELETE", "messages", 200)
	s.want(s.pin(`{"kind":"rate"}`), "1m", 0, `line 5`)
}

// Silence is 0 only since something is known.
func TestCharts_PauseBeforeTheFirstMessage(t *testing.T) {
	s := newChartStand(t)
	s.say("a", "x", -10, "1")
	s.want("1", "1m", -60, `line 5 <nil>[]`)
}

// The same number of topics without a line, whenever the chart was pinned.
func TestCharts_MoreOfANewChart(t *testing.T) {
	s := newChartStand(t)
	for i := range 40 {
		s.say("a", fmt.Sprintf("t/%02d", i), -20, "1")
	}
	s.m.queue.Flush()
	is(t, s.api("GET", "charts/data?ids="+s.pin(`{"topic":"#"}`), 200), "30", "data", 0, "lines_more")
}

// A chart that could not be filled is on the board, and the answer says so.
func TestCharts_NotFilled(t *testing.T) {
	s := newChartStand(t)
	s.say("x", "a", -10, "1")
	s.m.queue.Flush()
	if _, err := s.db.Exec(`ALTER TABLE mqtt_topics RENAME COLUMN last_at TO gone_at`); err != nil {
		t.Fatal(err)
	}
	id := s.pin(`{"topic":"#"}`)
	if got := names(s.api("GET", "charts", 200), "id"); got != "1 2 "+id {
		t.Errorf("charts: %s", got)
	}
}

// What goes by age or by size goes for all topics at one time: a topic that
// speaks seldom must not take the history of the others with it.
func TestCharts_NewRateOfAllAfterPruning(t *testing.T) {
	s := newChartStand(t)
	s.say("a", "seldom", -5000, "1")
	for i := range 600 {
		s.say("a", "often", float64(i-600), fmt.Sprint(i))
	}
	s.say("a", "seldom", -20, "2")
	s.m.queue.Flush()
	if _, err := s.m.PruneBefore(t.Context(), time.Unix(s.now-4000, 0)); err != nil {
		t.Fatal(err)
	}
	s.want(s.pin(`{"kind":"rate"}`), "5m", 0, s.lines("1", "5m", 0))
	// The topic that lost its old message by age begins with the one it has.
	s.want(s.pin(`{"kind":"rate","topic":"seldom"}`), "1m", 0, `line 5 seldom[[-20,0.2,0.2,0.2],[-15,0,0,0],[-10,0,0,0],[-5,0,0,0]]`)
}
