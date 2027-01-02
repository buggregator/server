package mqtt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/testport"
)

const talk = `SELECT c.name, p.dir, p.type, COALESCE(t.name, '-'), COALESCE(p.code, '-'), p.ack_us IS NOT NULL, p.bad
	FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id LEFT JOIN mqtt_topics t ON t.id = p.topic_id WHERE c.name = ? ORDER BY p.id`

func TestTalk(t *testing.T) {
	for _, v := range []int{4, 5} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			s := newStand(t)
			listener := s.app(v, "pump", options{})
			listener.subscribe("shop/orders", "admin/all")
			shop := s.app(v, "shop", options{user: "shop", password: "hunter-two"})
			shop.publish("shop/orders", `{"id":1}`, 1)
			listener.want(mqttwire.Publish)
			shop.publish("shop/orders", `{"id":2}`, 2)
			listener.want(mqttwire.Publish)
			shop.send([]byte{0xc0, 0})
			shop.want(mqttwire.Pingresp)
			shop.publish("admin/prices", "3.5", 1)
			shop.bye()

			refused, bad := "0 1 0", 0
			if v == 5 {
				refused, bad = "135 1 1", 1
			}
			s.until([]string{"shop up CONNECT - - 0 0", "shop down CONNACK - 0 0 0", "shop up PUBLISH shop/orders 0 1 0",
				"shop up PUBLISH shop/orders 0 1 0", "shop up PUBLISH admin/prices " + refused, "shop up DISCONNECT - - 0 0"}[:5], talk+` LIMIT 5`, "shop")
			s.until([]string{"app 0 1"}, `SELECT ended_by, end_code, pings FROM mqtt_links WHERE login = 'shop'`)
			// A goodbye is no break.
			s.until([]string{fmt.Sprintf("shop 0 0 3 0 %d 0 1", bad)}, `SELECT name, online, broke, sent, recv, refused, breaks, links FROM mqtt_clients WHERE name = 'shop'`)
			s.until([]string{"pump 1 0 0 2 1 0 1"}, `SELECT name, online, broke, sent, recv, refused, breaks, links FROM mqtt_clients WHERE name = 'pump'`)
			s.until([]string{"admin/all 1 128", "shop/orders 1 1"}, `SELECT filter, qos, granted FROM mqtt_subs`)
			// One message, however many got it, and each delivery knows it.
			s.until([]string{`shop/orders 1 shop link 1 json 8 1 {"id":1}`, `shop/orders 2 shop link 2 json 8 1 {"id":2}`, "admin/prices 1 shop link 1 number 3 0 3.5"},
				`SELECT t.name, m.n, c.name, m.by, m.qos, m.kind, m.size, m.heard, m.body FROM mqtt_messages m
				JOIN mqtt_topics t ON t.id = m.topic_id JOIN mqtt_clients c ON c.id = m.client_id ORDER BY m.id`)
			s.until([]string{"1 1", "2 1"}, `SELECT p.message_id, p.sure FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id
				WHERE c.name = 'pump' AND p.type = 'PUBLISH' ORDER BY p.id`)

			s.broker.mu.Lock()
			defer s.broker.mu.Unlock()
			for name, a := range map[string]*app{"pump": listener, "shop": shop} {
				if !bytes.Equal(s.broker.got[name].Bytes(), a.out.Bytes()) {
					t.Errorf("%s: the broker got other bytes than were sent", name)
				}
			}
			if in, sent := shop.in.Bytes(), s.broker.sent["shop"].Bytes(); !bytes.HasPrefix(sent, in) || len(in) == 0 {
				t.Errorf("the app got %x of %x", in, sent)
			}
			if strings.Contains(s.everything(), "hunter") {
				t.Error("the password is stored")
			}
		})
	}
}

// Any bytes in any pieces come out the same, on both ways.
func TestBytesStay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	big := publishBytes(4, "big", strings.Repeat("0123456789abcdef", 200_000), 1, 3, 0)
	for name, up := range map[string][]byte{
		"MQTT, a message of 3 MB": slices.Concat(connectBytes(4, "a", options{}), big, []byte{0xc0, 0}),
		"not MQTT":                []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
		"a broken packet":         slices.Concat(connectBytes(5, "a", options{}), wire(0x82, []byte{0, 1, 0, 9, 'a'}), []byte{0xc0, 0}),
		"nothing":                 nil,
	} {
		t.Run(name, func(t *testing.T) {
			s := startStand(t, openDB(t), nil, ln.Addr().String())
			down := slices.Concat([]byte{0x20, 2, 0, 0}, big)
			gotUp := make(chan []byte, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				var said sync.WaitGroup // Close would cut what is still being said
				said.Go(func() { _, _ = c.Write(down); _ = c.(*net.TCPConn).CloseWrite() })
				raw, _ := io.ReadAll(c)
				said.Wait()
				gotUp <- raw
			}()
			c, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			go func() {
				for piece := range slices.Chunk(up, 70_001) {
					_, _ = c.Write(piece)
				}
				_ = c.(*net.TCPConn).CloseWrite()
			}()
			_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
			got, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(got, down) {
				t.Errorf("down: %d bytes of %d, %v", len(got), len(down), err)
			}
			if raw := <-gotUp; !bytes.Equal(raw, up) {
				t.Errorf("up: %d bytes of %d", len(raw), len(up))
			}
		})
	}
}

// What fails in the recording is not felt by the app.
func TestRecordFails(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "shop", options{})
	a.publish("x", "1", 1)
	s.m.queue.Flush()
	s.db.Close()
	a.publish("x", "2", 1)
	s.m.queue.Flush()
	a.publish("x", "3", 1)
	if s.m.queue.Dropped() == 0 {
		t.Error("the loss is not counted")
	}
	s.m.front.record = func(frame) bool { panic("boom") }
	b := s.app(4, "shop-2", options{})
	b.publish("x", "4", 1)
}

func TestBrokerNotReached(t *testing.T) {
	for v, code := range map[int]byte{4: 3, 5: 0x88} {
		s := startStand(t, openDB(t), nil, testport.Nobody)
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(slices.Concat(connectBytes(v, "shop", options{}), publishBytes(v, "x", "sent at once", 0, 0, 0)))
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		got, err := io.ReadAll(c)
		if err != nil || len(got) < 4 || got[0] != 0x20 || got[3] != code {
			t.Errorf("%d: %x, %v", v, got, err)
		}
		c.Close()
		s.until([]string{fmt.Sprintf("network %d broker_refused", code)}, `SELECT ended_by, end_code, end_reason FROM mqtt_links`)
		s.until([]string{"0 1 1"}, `SELECT online, breaks, refused FROM mqtt_clients`)
	}
}

// A check of the port leaves no trace, a talk that is not MQTT one packet.
func TestNoSignIn(t *testing.T) {
	s := newStand(t)
	for _, say := range []string{"", "GET / HTTP/1.1\r\n\r\n"} {
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, say)
		_ = c.(*net.TCPConn).CloseWrite()
		_, _ = io.ReadAll(c)
		c.Close()
	}
	s.until([]string{"(no name) 127.0.0.1 unreadable 1", "(no name) 127.0.0.1 closed 1"},
		`SELECT c.name, p.type, p.bad FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id ORDER BY p.id`)
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_links`)
}

func TestStop(t *testing.T) {
	s := newStand(t)
	a := s.app(5, "shop", options{})
	stopped := make(chan struct{})
	go func() { _ = s.m.front.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("an open connection holds up the stop")
	}
	if _, err := a.r.Next(); err == nil {
		t.Error("the app is still connected")
	}
	s.until([]string{"buggregator 0"}, `SELECT l.ended_by, c.breaks FROM mqtt_links l JOIN mqtt_clients c ON c.id = l.client_id`)
}

func TestStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if err := (&front{addr: ln.Addr().String(), upstream: &remote{Address: mqttwire.Address{Host: "127.0.0.1:1"}}}).Start(context.Background()); err == nil {
		t.Error("a taken port is no error")
	} else if !strings.Contains(err.Error(), "MQTT_ADDR=off") || !strings.Contains(err.Error(), "new since v2.25.0") {
		t.Errorf("the log does not say what to do: %v", err)
	}
	own := func(ip string) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }
	for _, c := range []struct {
		upstream string
		own      *net.TCPAddr
		want     bool
	}{
		{fmt.Sprintf("127.0.0.1:%d", port), own("::"), true},
		{fmt.Sprintf("localhost:%d", port), own("0.0.0.0"), true},
		{fmt.Sprintf("127.0.0.1:%d", port), own("127.0.0.1"), true},
		{fmt.Sprintf("127.0.0.2:%d", port), own("127.0.0.1"), false},
		{"127.0.0.1:1", own("::"), false},
		{fmt.Sprintf("192.0.2.1:%d", port), own("::"), false},
	} {
		if got := isSelf(context.Background(), c.upstream, c.own); got != c.want {
			t.Errorf("%s behind %s: %v", c.upstream, c.own, got)
		}
	}
	for in, want := range map[string]string{
		"mosquitto": "mosquitto:1883", " mqtt://me:pw@broker:1884/ ": "broker:1884", "[::1]:1883": "[::1]:1883",
		"mqtts://me:pw@broker": "broker:8883 tls", "ssl://broker:1": "broker:1 tls", "http://broker": "", "mqtt://": "", ":1883": "",
		"ws://me:pw@broker": "broker:80 ws://broker/mqtt", "ws://broker:9001/": "broker:9001 ws://broker:9001/",
		"wss://broker/a?key=x#y": "broker:443 wss://broker/a?key=x tls",
	} {
		a, err := mqttwire.Upstream(in)
		got := a.Host
		if a.URL != "" {
			got += " " + a.URL
		}
		if a.TLS {
			got += " tls"
		}
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q is %q, %v; want %q", in, got, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Error("a login is in the error")
		}
	}
	if m := New(Config{Addr: ":1883", Upstream: "http://broker"}); m.TCPServers() != nil {
		t.Error("with an upstream that cannot be used the port must stay closed")
	}
}

// Many apps at once, for the race detector: nothing is lost or mixed up.
func TestManyApps(t *testing.T) {
	s := newStand(t)
	listener := s.app(5, "all", options{})
	listener.subscribe("#")
	const apps, each = 8, 40
	var wg sync.WaitGroup
	for i := range apps {
		wg.Go(func() {
			a := s.app(4+i%2, fmt.Sprintf("app-%d", i), options{})
			for n := range each {
				a.publish(fmt.Sprintf("t/%d", i), fmt.Sprintf("%d-%d", i, n), 1)
			}
			a.bye()
		})
	}
	wg.Wait()
	for range apps * each {
		listener.want(mqttwire.Publish)
	}
	s.until([]string{fmt.Sprintf("%d %d %d", apps*each, apps*each, apps*each)}, `SELECT COUNT(*), SUM(heard), SUM(by = 'link') FROM mqtt_messages`)
	s.until([]string{fmt.Sprint(apps * each)}, `SELECT COUNT(*) FROM mqtt_packets WHERE dir = 'up' AND type = 'PUBLISH' AND ack_us IS NOT NULL AND bad = 0`)
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_packets d JOIN mqtt_messages m ON m.id = d.message_id WHERE d.dir = 'down' AND d.topic_id != m.topic_id OR d.sure = 0`)
}
