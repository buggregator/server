package mqtt

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/testport"
)

func wire(first byte, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	out := []byte{first}
	for n := len(b); ; {
		d := byte(n & 0x7f)
		if n >>= 7; n == 0 {
			return append(append(out, d), b...)
		}
		out = append(out, d|0x80)
	}
}

func str(s string) []byte { return append([]byte{byte(len(s) >> 8), byte(len(s))}, s...) }

func length(n int) []byte {
	var out []byte
	for ; n > 127; n >>= 7 {
		out = append(out, byte(n&127)|128)
	}
	return append(out, byte(n))
}

// none are the empty properties of 5.0.
func none(v int) []byte {
	if v == 5 {
		return []byte{0}
	}
	return nil
}

type options struct {
	user, password, willTopic, will string
	props, willProps                []byte // without their length
	session                         bool   // go on with that of before, and keep it
}

func connectBytes(v int, name string, o options) []byte {
	flags, tail := byte(2), []byte{}
	if o.session {
		flags = 0
	}
	if o.willTopic != "" {
		flags |= 4
		tail = slices.Concat(none(v), str(o.willTopic), str(o.will))
		if o.willProps != nil {
			tail = slices.Concat(length(len(o.willProps)), o.willProps, str(o.willTopic), str(o.will))
		}
	}
	if o.user != "" {
		flags |= 0xc0
		tail = slices.Concat(tail, str(o.user), str(o.password))
	}
	props := none(v)
	if o.props != nil {
		props = append(length(len(o.props)), o.props...)
	}
	protocol := "MQTT"
	if v == 3 {
		protocol = "MQIsdp"
	}
	return wire(0x10, str(protocol), []byte{byte(v), flags, 0, 60}, props, str(name), tail)
}

func publishBytes(v int, topic, content string, qos, id, flags byte) []byte {
	var number []byte
	if qos > 0 {
		number = []byte{0, id}
	}
	return wire(0x30|qos<<1|flags, str(topic), number, none(v), []byte(content))
}

// broker is a small MQTT broker: it signs everybody in, passes messages on to
// those who asked for the very topic, or for #, and refuses topics of admin/. To
// those of silent/ it says nothing, to those of late/ only after lateTime.
const lateTime = 500 * time.Millisecond

type broker struct {
	t        *testing.T
	ln       net.Listener
	mu       sync.Mutex
	subs     map[net.Conn]map[string]bool
	version  map[net.Conn]byte
	retained map[string][]byte
	got      map[string]*bytes.Buffer // all bytes, by the name of the client
	sent     map[string]*bytes.Buffer
	refuse   byte   // code for CONNACK
	hello    []byte // the whole CONNACK instead
	session  byte   // 1: it goes on with that of before
	old      bool   // it does not know 5.0
	closes   bool   // that it does not say: it ends the connection
}

func newBroker(t *testing.T) *broker {
	t.Helper()
	ln, err := net.Listen("tcp", testport.Hold(t))
	if err != nil {
		t.Fatal(err)
	}
	b := &broker{t: t, ln: ln, subs: map[net.Conn]map[string]bool{}, version: map[net.Conn]byte{}, retained: map[string][]byte{},
		got: map[string]*bytes.Buffer{}, sent: map[string]*bytes.Buffer{}}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(c)
		}
	}()
	return b
}

func (b *broker) serve(c net.Conn) {
	defer c.Close()
	var link mqttwire.Link
	var name string
	var will *mqttwire.Will
	var got bytes.Buffer
	r := link.Reader(mqttwire.Up, io.TeeReader(c, &got))
	send := func(to net.Conn, raw []byte) {
		if to == c && b.sent[name] != nil {
			b.sent[name].Write(raw)
		}
		_, _ = to.Write(raw)
	}
	say := func(topic string, content []byte, retain byte) {
		for to, filters := range b.subs {
			if filters[topic] || filters["#"] {
				send(to, publishBytes(int(b.version[to]), topic, string(content), 0, 0, retain))
			}
		}
	}
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs, c)
		if will != nil {
			say(will.Topic, will.Content, 0)
		}
	}()
	for {
		p, err := r.Next()
		if err != nil {
			return
		}
		b.mu.Lock()
		v5 := b.version[c] == 5
		switch p.Type {
		case mqttwire.Connect:
			name, will = p.Connect.ClientID, p.Connect.Will
			b.version[c], v5 = p.Connect.Version, p.Connect.Version == 5
			if b.old && v5 {
				if !b.closes {
					_, _ = c.Write(wire(0x20, []byte{0, 1}))
				}
				will = nil
				b.mu.Unlock()
				return
			}
			b.got[name], b.sent[name] = &got, &bytes.Buffer{}
			b.subs[c] = map[string]bool{}
			answer := []byte{b.session, b.refuse}
			if v5 && name == "" {
				answer = slices.Concat(answer, []byte{byte(3 + len("given-7"))}, []byte{0x12}, str("given-7"))
			} else if v5 {
				answer = append(answer, 0)
			}
			if b.hello != nil {
				answer = b.hello
			}
			send(c, wire(0x20, answer))
			if b.refuse != 0 {
				will = nil
				b.mu.Unlock()
				return
			}
		case mqttwire.Subscribe:
			codes := []byte{}
			for _, f := range p.Filters {
				if strings.HasPrefix(f.Name, "admin/") {
					codes = append(codes, 0x80)
					continue
				}
				codes = append(codes, f.QoS)
				b.subs[c][f.Name] = true
			}
			send(c, wire(0x90, []byte{byte(p.ID >> 8), byte(p.ID)}, none(int(b.version[c])), codes))
			for topic, content := range b.retained {
				if b.subs[c][topic] {
					send(c, publishBytes(int(b.version[c]), topic, string(content), 0, 0, 1))
				}
			}
		case mqttwire.Publish:
			id := []byte{byte(p.ID >> 8), byte(p.ID)}
			if strings.HasPrefix(p.Topic, "silent/") {
				break
			}
			if strings.HasPrefix(p.Topic, "late/") {
				time.AfterFunc(lateTime, func() {
					b.mu.Lock()
					defer b.mu.Unlock()
					send(c, wire(0x40, id))
				})
				break
			}
			if refused := v5 && strings.HasPrefix(p.Topic, "admin/"); refused {
				send(c, wire(0x40, id, []byte{0x87}))
				break
			}
			if p.Retain {
				b.retained[p.Topic] = bytes.Clone(p.Content)
			}
			say(p.Topic, p.Content, 0)
			switch p.QoS {
			case 1:
				send(c, wire(0x40, id))
			case 2:
				send(c, wire(0x50, id))
			}
		case mqttwire.Pubrel:
			send(c, wire(0x70, []byte{byte(p.ID >> 8), byte(p.ID)}))
		case mqttwire.Pingreq:
			send(c, []byte{0xd0, 0})
		case mqttwire.Disconnect:
			will = nil
		}
		b.mu.Unlock()
	}
}

type stand struct {
	t      *testing.T
	m      *Module
	db     *sql.DB
	broker *broker
	addr   string
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrator := storage.NewMigrator(db)
	if err := (&Module{}).RegisterMigrations(migrator); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Run(); err != nil {
		t.Fatal(err)
	}
	return db
}

func newStand(t *testing.T) *stand {
	t.Helper()
	b := newBroker(t)
	return startStand(t, openDB(t), b, b.ln.Addr().String())
}

func startStand(t *testing.T, db *sql.DB, b *broker, upstream string) *stand {
	t.Helper()
	return runStand(t, db, b, New(Config{Addr: "127.0.0.1:0", Upstream: upstream}))
}

func runStand(t *testing.T, db *sql.DB, b *broker, m *Module) *stand {
	t.Helper()
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	s := &stand{t: t, m: m, db: db, broker: b}
	if err := m.front.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.addr = m.front.ln.Addr().String()
	t.Cleanup(s.stop)
	return s
}

func (s *stand) stop() {
	_ = s.m.front.Stop()
	s.m.Close()
}

// app is a client of the stand that speaks in bytes.
type app struct {
	t       *testing.T
	c       net.Conn
	r       *mqttwire.Reader
	v       int
	in, out bytes.Buffer
}

func (s *stand) app(v int, name string, o options) *app {
	s.t.Helper()
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { c.Close() })
	a := &app{t: s.t, c: c, v: v}
	link := &mqttwire.Link{}
	hello := connectBytes(v, name, o)
	up := link.Reader(mqttwire.Up, bytes.NewReader(hello)) // tells the link its version
	_, _ = up.Next()
	a.r = link.Reader(mqttwire.Down, io.TeeReader(c, &a.in))
	a.send(hello)
	a.want(mqttwire.Connack)
	return a
}

func (a *app) send(raw []byte) {
	a.t.Helper()
	a.out.Write(raw)
	if _, err := a.c.Write(raw); err != nil {
		a.t.Fatal(err)
	}
}

// want reads up to a packet of this type.
func (a *app) want(typ mqttwire.Type) *mqttwire.Packet {
	a.t.Helper()
	_ = a.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		p, err := a.r.Next()
		if err != nil {
			a.t.Fatalf("no %s: %v", typ, err)
		}
		if p.Type == typ {
			return p
		}
	}
}

func (a *app) subscribe(filters ...string) {
	a.t.Helper()
	body := append([]byte{0, 9}, none(a.v)...)
	for _, f := range filters {
		body = slices.Concat(body, str(f), []byte{1})
	}
	a.send(wire(0x82, body))
	a.want(mqttwire.Suback)
}

// publish returns when the broker has answered.
func (a *app) publish(topic, content string, qos byte) *mqttwire.Packet {
	a.t.Helper()
	a.send(publishBytes(a.v, topic, content, qos, 7, 0))
	switch qos {
	case 1:
		return a.want(mqttwire.Puback)
	case 2:
		p := a.want(mqttwire.Pubrec)
		a.send(wire(0x62, []byte{0, 7}))
		a.want(mqttwire.Pubcomp)
		return p
	}
	return nil
}

func (a *app) bye() {
	a.send([]byte{0xe0, 0})
	a.c.Close()
}

// rows asks the tables when all that was recorded is stored: a line per row,
// the columns apart by spaces, NULL as -.
func (s *stand) rows(query string, args ...any) []string {
	s.t.Helper()
	s.m.queue.Flush()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	list := []string{}
	for rows.Next() {
		values, to := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			to[i] = &values[i]
		}
		if err := rows.Scan(to...); err != nil {
			s.t.Fatal(err)
		}
		line := make([]string, len(values))
		for i, v := range values {
			switch v := v.(type) {
			case nil:
				line[i] = "-"
			case []byte:
				line[i] = string(v)
			default:
				line[i] = fmt.Sprint(v)
			}
		}
		list = append(list, strings.Join(line, " "))
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return list
}

// until waits for the rows of a query to be so.
func (s *stand) until(want []string, query string, args ...any) {
	s.t.Helper()
	var got []string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if got = s.rows(query, args...); slices.Equal(got, want) {
			return
		}
	}
	s.t.Fatalf("%s:\n got %q\nwant %q", query, got, want)
}

// everything is all text and bytes of all tables.
func (s *stand) everything() string {
	var all strings.Builder
	for _, table := range []string{"clients", "links", "subs", "topics", "messages", "packets"} {
		for _, row := range s.rows(`SELECT * FROM mqtt_` + table) {
			all.WriteString(row + "\n")
		}
	}
	return all.String()
}

func note(t *testing.T, raw string) map[string]any {
	t.Helper()
	var v struct{ Note map[string]any }
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v.Note
}
