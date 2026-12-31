package mqttwire

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"
)

// caught is a line of testdata: the scenario of the trial (#14585) between
// mqtt.js 5.18.1 and Mosquitto 2, caught on the wire, with what the parser of
// mqtt.js (mqtt-packet) makes of the same bytes. The two AUTH are written by
// mqtt-packet: Mosquitto has no such sign-in.
type caught struct {
	Link   int
	Dir    string
	Hex    string
	Packet map[string]any
}

func readCaught(t testing.TB, name string) []caught {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []caught
	for s := bufio.NewScanner(f); s.Scan(); {
		var c caught
		if err := json.Unmarshal(s.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// readAll reads src to its end and returns the packets and what went on.
func readAll(t testing.TB, l *Link, dir Direction, src io.Reader) ([]*Packet, []byte) {
	t.Helper()
	var out bytes.Buffer
	var packets []*Packet
	r := l.Reader(dir, src)
	for {
		p, err := r.Next()
		if err != nil {
			if err != io.EOF {
				t.Fatalf("the end is %v, want EOF", err)
			}
			return packets, out.Bytes()
		}
		if err := r.Pass(&out); err != nil {
			t.Fatal(err)
		}
		packets = append(packets, p)
	}
}

var propNames = map[string]PropID{
	"topicAliasMaximum": TopicAliasMaximum, "maximumPacketSize": MaximumPacketSize, "receiveMaximum": ReceiveMaximum,
	"contentType": ContentType, "responseTopic": ResponseTopic, "correlationData": CorrelationData,
	"messageExpiryInterval": MessageExpiry, "topicAlias": TopicAlias, "willDelayInterval": WillDelay,
	"authenticationMethod": AuthMethod, "authenticationData": AuthData, "reasonString": ReasonString,
}

func sameProps(t *testing.T, got Props, want any) {
	t.Helper()
	n := 0
	m, _ := want.(map[string]any)
	for name, v := range m {
		n++
		if name == "userProperties" {
			for k, v := range v.(map[string]any) {
				if !slices.Contains(got, Prop{ID: UserProperty, Name: k, Text: v.(string)}) {
					t.Errorf("no user property %s=%v in %+v", k, v, got)
				}
			}
			continue
		}
		id, ok := propNames[name]
		if !ok {
			t.Fatalf("the test does not know the property %s", name)
		}
		switch v := v.(type) {
		case float64:
			if num, ok := got.Num(id); !ok || num != uint32(v) {
				t.Errorf("%s = %d, want %v", name, num, v)
			}
		case string:
			switch id {
			case CorrelationData:
				v = string(unhex(t, v))
			case AuthData:
				v = ""
			}
			if got.Text(id) != v {
				t.Errorf("%s = %q, want %q", name, got.Text(id), v)
			}
		}
	}
	if len(got) != n {
		t.Errorf("%d properties, want %d: %+v", len(got), n, got)
	}
}

func TestCaughtPackets(t *testing.T) {
	for name, wantTypes := range map[string]int{"mqtt311.jsonl": 14, "mqtt5.jsonl": 15} {
		t.Run(name, func(t *testing.T) {
			lines := readCaught(t, name)
			types := map[Type]bool{}
			for link := 1; link <= 2; link++ {
				var l Link
				for dir, dirName := range []string{"up", "down"} {
					var stream []byte
					var want []caught
					for _, c := range lines {
						if c.Link == link && c.Dir == dirName {
							stream = append(stream, unhex(t, c.Hex)...)
							want = append(want, c)
						}
					}
					packets, passed := readAll(t, &l, Direction(dir), iotest.HalfReader(bytes.NewReader(stream)))
					if !bytes.Equal(passed, stream) {
						t.Error("other bytes went on than came in")
					}
					if len(packets) != len(want) {
						t.Fatalf("%d packets, want %d", len(packets), len(want))
					}
					topics := map[any]string{}
					for i, p := range packets {
						types[p.Type] = true
						t.Run(fmt.Sprintf("%d-%s-%d-%s", link, dirName, i, p.Type), func(t *testing.T) {
							samePacket(t, p, want[i], topics)
						})
					}
				}
			}
			if len(types) != wantTypes {
				t.Errorf("%d types of packets were read, want %d: %v", len(types), wantTypes, types)
			}
		})
	}
}

func samePacket(t *testing.T, p *Packet, c caught, topics map[any]string) {
	w := c.Packet
	if p.Err != nil || p.Partial {
		t.Fatalf("err %v, partial %v", p.Err, p.Partial)
	}
	if p.Type.String() != strings.ToUpper(w["cmd"].(string)) || int(p.Size) != len(c.Hex)/2 {
		t.Errorf("%s of %d bytes, want %s of %d", p.Type, p.Size, w["cmd"], len(c.Hex)/2)
	}
	if id, _ := w["messageId"].(float64); int(id) != int(p.ID) {
		t.Errorf("number %d, want %v", p.ID, id)
	}
	if len(p.Hidden) == 0 && hex.EncodeToString(p.Head) != c.Hex {
		t.Errorf("head %x, want %s", p.Head, c.Hex)
	}
	sameProps(t, p.Props, w["properties"])
	if code, ok := w["reasonCode"].(float64); ok && (len(p.Codes) != 1 || p.Codes[0] != byte(code)) {
		t.Errorf("codes %v, want %v", p.Codes, code)
	}
	if code, ok := w["returnCode"].(float64); ok && (len(p.Codes) != 1 || p.Codes[0] != byte(code)) {
		t.Errorf("codes %v, want %v", p.Codes, code)
	}
	if granted, ok := w["granted"].([]any); ok && p.Type == Suback || len(granted) > 0 {
		var codes []any
		for _, c := range p.Codes {
			codes = append(codes, float64(c))
		}
		if !reflect.DeepEqual(codes, granted) {
			t.Errorf("codes %v, want %v", codes, granted)
		}
	}
	switch p.Type {
	case Connect:
		i := p.Connect
		user, _ := w["username"].(string)
		if i.ClientID != w["clientId"] || i.Username != user || i.HasUsername != (user != "") || i.HasPassword != (w["password"] != nil) ||
			float64(i.Version) != w["protocolVersion"] || i.Clean != w["clean"] || float64(i.KeepAlive) != w["keepalive"] {
			t.Errorf("%+v, want %v", i, w)
		}
		will, _ := w["will"].(map[string]any)
		if (i.Will != nil) != (will != nil) {
			t.Fatalf("will %+v, want %v", i.Will, will)
		}
		if will != nil {
			if i.Will.Topic != will["topic"] || hex.EncodeToString(i.Will.Content) != will["payload"] ||
				float64(i.Will.QoS) != will["qos"] || i.Will.Retain != will["retain"] {
				t.Errorf("will %+v, want %v", i.Will, will)
			}
			sameProps(t, i.Will.Props, will["properties"])
		}
	case Connack:
		if p.SessionPresent != w["sessionPresent"] {
			t.Errorf("session present %v", p.SessionPresent)
		}
	case Publish:
		topic := w["topic"].(string)
		if alias, ok := p.Props.Num(TopicAlias); ok {
			if topic == "" {
				topic = topics[alias]
			}
			topics[alias] = topic
		}
		content, _ := w["payload"].(string)
		if p.Topic != topic || topic == "" || hex.EncodeToString(p.Content) != content || int(p.ContentSize) != len(p.Content) ||
			float64(p.QoS) != w["qos"] || p.Retain != w["retain"] || p.Dup != w["dup"] {
			t.Errorf("%+v, want %v", p, w)
		}
	case Subscribe:
		subs := w["subscriptions"].([]any)
		if len(subs) != len(p.Filters) {
			t.Fatalf("filters %+v, want %v", p.Filters, subs)
		}
		for i, s := range subs {
			s := s.(map[string]any)
			nl, _ := s["nl"].(bool)
			rap, _ := s["rap"].(bool)
			rh, _ := s["rh"].(float64)
			if want := (Filter{s["topic"].(string), uint8(s["qos"].(float64)), nl, rap, uint8(rh)}); p.Filters[i] != want {
				t.Errorf("filter %+v, want %+v", p.Filters[i], want)
			}
		}
	case Unsubscribe:
		var names []any
		for _, f := range p.Filters {
			names = append(names, f.Name)
		}
		if !reflect.DeepEqual(names, w["unsubscriptions"]) {
			t.Errorf("filters %v, want %v", names, w["unsubscriptions"])
		}
	}
}

// packet builds a packet around body.
func packet(first byte, body ...[]byte) []byte {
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

// connect5 opens a link of 5.0, connect3 one of 3.1.1.
var (
	connect5 = packet(0x10, str("MQTT"), []byte{5, 2, 0, 60, 0}, str("c"))
	connect3 = packet(0x10, str("MQTT"), []byte{4, 2, 0, 60}, str("c"))
)

func TestUnreadable(t *testing.T) {
	for name, tc := range map[string]struct {
		dir  Direction
		in   []byte
		head string
	}{
		"HTTP":                    {Up, []byte("GET / HTTP/1.1\r\nAuthorization: Bearer s3cret\r\n\r\n"), "GET"},
		"TLS":                     {Up, unhex(t, "16 03 01 02 00 01 00"), "\x16\x03\x01"},
		"begins with PUBLISH":     {Up, packet(0x30, str("a")), "0\x03\x00"},
		"broker is SMTP":          {Down, []byte("220 mail ready\r\n"), "220"},
		"broker begins with PING": {Down, []byte{0xd0, 0}, "\xd0\x00"},
		"one byte":                {Up, []byte{0}, "\x00"},
		"length of five bytes":    {Up, unhex(t, "10 ff ff ff ff 01 00"), "\x10\xff\xff"},
	} {
		t.Run(name, func(t *testing.T) {
			packets, passed := readAll(t, &Link{}, tc.dir, bytes.NewReader(tc.in))
			if !bytes.Equal(passed, tc.in) {
				t.Errorf("went on: %q", passed)
			}
			if len(packets) != 1 {
				t.Fatalf("%d packets, want one to the end", len(packets))
			}
			p := packets[0]
			if p.Type != Unreadable || p.Err != ErrNotMQTT || string(p.Head) != tc.head || int(p.Size) != len(tc.in) {
				t.Errorf("%s, %v, head %q, size %d", p.Type, p.Err, p.Head, p.Size)
			}
		})
	}
}

// A packet with a fault is told, and the ones after it are read on.
func TestFaultyPacket(t *testing.T) {
	ping := []byte{0xc0, 0}
	for name, tc := range map[string]struct {
		open, in []byte
		want     error
	}{
		"SUBSCRIBE without topics":  {connect3, packet(0x82, []byte{0, 1}), errNoFilters},
		"SUBSCRIBE cut in the name": {connect3, packet(0x82, []byte{0, 1, 0, 9, 'a'}), errShort},
		"SUBSCRIBE without options": {connect3, packet(0x82, []byte{0, 1}, str("a")), errShort},
		"SUBSCRIBE with QoS 3":      {connect3, packet(0x82, []byte{0, 1}, str("a"), []byte{3}), errFlags},
		"options of 5.0 in 3.1.1":   {connect3, packet(0x82, []byte{0, 1}, str("a"), []byte{4}), errFlags},
		"number 0":                  {connect3, packet(0x40, []byte{0, 0}), errNoID},
		"too long PUBACK":           {connect3, packet(0x40, []byte{0, 1, 0}), errLeft},
		"PUBLISH without a topic":   {connect3, packet(0x30, str("")), errNoTopic},
		"AUTH in 3.1.1":             {connect3, packet(0xf0), errOnlyIn5},
		"unknown property":          {connect5, packet(0x30, str("a"), []byte{2, 0x7f, 0}), errProp},
		"properties past the end":   {connect5, packet(0x30, str("a"), []byte{9, 1, 0}), errShort},
		"endless number":            {connect5, packet(0x30, str("a"), unhex(t, "ff ff ff ff 01")), errNumber},
	} {
		t.Run(name, func(t *testing.T) {
			in := slices.Concat(tc.open, tc.in, ping)
			packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(in))
			if !bytes.Equal(passed, in) {
				t.Errorf("went on: %x", passed)
			}
			next := Pingreq
			if tc.want == errOnlyIn5 {
				next = Unreadable // after a faulty sign-in the rest may be a secret
			}
			if len(packets) != 3 || packets[1].Err != tc.want || packets[2].Type != next {
				t.Fatalf("%d packets, the second with %v, want %v", len(packets), packets[1].Err, tc.want)
			}
		})
	}
}

func TestVersions(t *testing.T) {
	old := packet(0x10, str("MQIsdp"), []byte{3, 2, 0, 60}, str("c"))
	bridge := packet(0x10, str("MQTT"), []byte{0x84, 2, 0, 60}, str("c"))
	for want, in := range map[uint8][]byte{3: old, 4: bridge, 5: connect5} {
		var l Link
		packets, _ := readAll(t, &l, Up, bytes.NewReader(in))
		if p := packets[0]; p.Err != nil || p.Connect.Version != want || p.Connect.ClientID != "c" {
			t.Errorf("%d: %v, %+v", want, p.Err, p.Connect)
		}
		// Also a broker that does not know 5.0 is understood.
		packets, _ = readAll(t, &l, Down, bytes.NewReader(unhex(t, "20 02 00 01")))
		if p := packets[0]; p.Err != nil || !bytes.Equal(p.Codes, []byte{1}) {
			t.Errorf("%d: CONNACK %v, %v", want, p.Err, p.Codes)
		}
	}
}

func TestCut(t *testing.T) {
	whole := packet(0x32, str("shop/x"), []byte{0, 7}, []byte("content"))
	for n := 1; n < len(whole); n++ {
		in := slices.Concat(connect3, whole[:n])
		packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(in))
		if !bytes.Equal(passed, in) {
			t.Errorf("%d: went on %x", n, passed)
		}
		if len(packets) != 2 || packets[1].Type != Publish || packets[1].Err != ErrCut {
			t.Fatalf("%d: %d packets, %v", n, len(packets), packets[len(packets)-1].Err)
		}
		if n >= 12 && (packets[1].Topic != "shop/x" || packets[1].ContentSize != 7) {
			t.Errorf("%d: %+v", n, packets[1])
		}
	}
	broken := errors.New("connection reset")
	r := new(Link).Reader(Up, io.MultiReader(bytes.NewReader(connect3), iotest.ErrReader(broken)))
	if _, err := r.Next(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Next(); err != broken {
		t.Errorf("the end is %v", err)
	}
}

const secret = "s3cret-s3cret"

func TestSecretsAreCutOut(t *testing.T) {
	flags := []byte{5, 0xc2, 0, 60}
	authData := slices.Concat([]byte{0x15}, str("SCRAM"), []byte{0x16}, str(secret))
	sized := func(b []byte) []byte { return append([]byte{byte(len(b))}, b...) }
	signIn := packet(0x10, str("MQTT"), flags, sized(authData), str("c"), str("shop"), str(secret))
	for name, tc := range map[string]struct {
		dir    Direction
		in     []byte // after connect5 on the way up
		hidden []string
		broken bool
	}{
		"CONNECT":                  {Up, signIn, []string{"authentication data", "password"}, false},
		"AUTH up":                  {Up, packet(0xf0, []byte{0x18}, sized(authData)), []string{"authentication data"}, false},
		"AUTH down":                {Down, packet(0xf0, []byte{0x18}, sized(authData)), []string{"authentication data"}, false},
		"CONNACK":                  {Down, packet(0x20, []byte{0, 0}, sized(authData)), []string{"authentication data"}, false},
		"a place it cannot be":     {Up, packet(0x30, str("a"), sized(authData)), []string{"authentication data"}, false},
		"the same, broken":         {Up, packet(0x30, str("a"), sized(slices.Concat([]byte{0x16, 0xff, 0xff}, []byte(secret)))), []string{"authentication data"}, true},
		"password past the end":    {Up, packet(0x10, str("MQTT"), flags, []byte{0}, str("c"), str("shop"), []byte{0xff, 0xff}, []byte(secret)), nil, true},
		"password without a flag":  {Up, packet(0x10, str("MQTT"), []byte{4, 0x82, 0, 60}, str("c"), str("shop"), str(secret)), nil, true},
		"no client id":             {Up, packet(0x10, str("MQTT"), []byte{4, 0xc2, 0, 60}, str("shop"), str(secret)), nil, true},
		"will flag without a will": {Up, packet(0x10, str("MQTT"), []byte{4, 0xc6, 0, 60}, str("c"), str("shop"), str(secret)), nil, true},
		"5.0 that says 3.1.1":      {Up, packet(0x10, str("MQTT"), []byte{4, 0xc2, 0, 60, 0}, str("c"), str("shop"), str(secret)), nil, true},
		"another protocol":         {Up, packet(0x10, str("MQTX"), flags, []byte{0}, str("c"), str("shop"), str(secret)), nil, true},
		"CONNACK, broken":          {Down, packet(0x20, []byte{0, 0, 40}, authData), nil, true},
		"AUTH, broken":             {Up, packet(0xf0, []byte{0x18, 40}, authData), nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(in []byte, broken bool) {
				t.Helper()
				var l Link
				if tc.dir == Down {
					readAll(t, &l, Up, bytes.NewReader(connect5))
				} else {
					in = slices.Concat(connect5, in)
				}
				packets, passed := readAll(t, &l, tc.dir, bytes.NewReader(in))
				if !bytes.Equal(passed, in) {
					t.Error("other bytes went on than came in")
				}
				p := packets[len(packets)-1]
				if (p.Err != nil) != broken {
					t.Errorf("err = %v", p.Err)
				}
				if tc.hidden != nil && !broken && !slices.Equal(p.Hidden, tc.hidden) {
					t.Errorf("hidden %v, want %v", p.Hidden, tc.hidden)
				}
				// Four letters of it are too many already.
				for _, all := range []string{fmt.Sprintf("%+v %+v", p, p.Connect), string(p.Head)} {
					for i := 0; i+4 <= len(secret); i++ {
						if part := secret[i : i+4]; strings.Contains(all, part) || strings.Contains(all, strings.Trim(fmt.Sprint([]byte(part)), "[]")) {
							t.Fatalf("%q of the secret is in %s", part, all)
						}
					}
				}
				if p.Connect != nil && p.Connect.Will != nil && broken {
					t.Errorf("a will out of a broken CONNECT: %+v", p.Connect.Will)
				}
			}
			check(tc.in, tc.broken)
			// The connection may end anywhere.
			for n := 3; n < len(tc.in); n++ {
				check(tc.in[:n], true)
			}
		})
	}
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(signIn))
	i := packets[0]
	if i.Connect.Username != "shop" || !i.Connect.HasPassword || i.Props.Text(AuthMethod) != "SCRAM" {
		t.Errorf("the login or the method is gone too: %+v, %+v", i.Connect, i.Props)
	}
}

func TestTopicAlias(t *testing.T) {
	say := func(topic string, alias byte) []byte {
		return packet(0x30, str(topic), []byte{3, 0x23, 0, alias}, []byte("x"))
	}
	topics := func(l *Link, dir Direction, open []byte, in ...[]byte) (out []string) {
		t.Helper()
		packets, _ := readAll(t, l, dir, bytes.NewReader(slices.Concat(open, slices.Concat(in...))))
		for _, p := range packets[1:] {
			if p.Err != nil {
				out = append(out, p.Err.Error())
				continue
			}
			out = append(out, p.Topic)
		}
		return out
	}
	unknown := errAlias.Error()
	var one Link
	if got, want := topics(&one, Up, connect5, say("a", 1), say("b", 2), say("", 1), say("", 2), say("c", 1), say("", 1), say("", 3), say("d", 0)),
		[]string{"a", "b", "a", "b", "c", "c", unknown, unknown}; !slices.Equal(got, want) {
		t.Errorf("up: %q, want %q", got, want)
	}
	connack := packet(0x20, []byte{0, 0, 0})
	if got, want := topics(&one, Down, connack, say("", 1), say("z", 1), say("", 1)), []string{unknown, "z", "z"}; !slices.Equal(got, want) {
		t.Errorf("down has numbers of its own: %q, want %q", got, want)
	}
	if got, want := topics(&Link{}, Up, connect5, say("", 1)), []string{unknown}; !slices.Equal(got, want) {
		t.Errorf("a new link begins without numbers: %q, want %q", got, want)
	}

	// A list too long to keep still has its number read.
	many := bytes.Repeat([]byte{0x26, 0, 0, 0, 0}, maxItems+1)
	many = append(many, 0x23, 0, 1)
	long := packet(0x30, str("far"), []byte{byte(len(many)&0x7f | 0x80), byte(len(many) >> 7)}, many)
	if got, want := topics(&Link{}, Up, connect5, long, say("", 1)), []string{"far", "far"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}

	r := new(Link).Reader(Up, nil)
	big := strings.Repeat("t", 65535)
	for i := 1; i <= 65535; i++ {
		r.learn(uint16(i), big) // strings share their bytes here
	}
	if r.aliasBytes > maxNames || len(r.aliases) != maxNames/65535 {
		t.Errorf("%d topics of %d bytes are kept", len(r.aliases), r.aliasBytes)
	}
	r.learn(1, "short")
	if r.aliases[1] != "short" {
		t.Error("a number is not given anew")
	}
}

// endless gives n bytes without having them.
type endless struct{ n int64 }

func (e *endless) Read(p []byte) (int, error) {
	if e.n == 0 {
		return 0, io.EOF
	}
	n := int(min(e.n, int64(len(p))))
	clear(p[:n])
	e.n -= int64(n)
	return n, nil
}

func TestHugePacketIsNotHeld(t *testing.T) {
	const content = 200 << 20
	head := append(str("big"), 0, 7)
	open := slices.Concat(connect3, packet(0x32, head)[:1], unhex(t, "87 80 80 64"), head)
	r := new(Link).Reader(Up, io.MultiReader(bytes.NewReader(open), &endless{content}, bytes.NewReader([]byte{0xc0, 0})))
	if _, err := r.Next(); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	p, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	if p.Err != nil || !p.Partial || p.Topic != "big" || p.ID != 7 || p.ContentSize != content || len(p.Content) > MaxHeld {
		t.Errorf("%v, partial %v, %s, %d, %d bytes, %d held", p.Err, p.Partial, p.Topic, p.ID, p.ContentSize, len(p.Content))
	}
	in, out := sha256.New(), sha256.New()
	in.Write(open[len(connect3):])
	_, _ = io.Copy(in, &endless{content})
	if err := r.Pass(out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(in.Sum(nil), out.Sum(nil)) {
		t.Error("other bytes went on than came in")
	}
	runtime.ReadMemStats(&after)
	if took := after.TotalAlloc - before.TotalAlloc; took > 8<<20 {
		t.Errorf("%d bytes were allocated for a packet of %d", took, p.Size)
	}
	if p, err := r.Next(); err != nil || p.Type != Pingreq {
		t.Errorf("after it: %v, %v", p, err)
	}

	// A promise of 256 MiB takes no memory, and the end inside is told.
	for _, first := range []byte{0x30, 0x82} {
		in := slices.Concat(connect3, []byte{first}, unhex(t, "ff ff ff 7f"), str("big"), make([]byte, MaxHeld+5))
		packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(in))
		if !bytes.Equal(passed, in) || len(packets) != 2 || packets[1].Err != ErrCut {
			t.Errorf("%x: %d packets, %v", first, len(packets), packets[1].Err)
		}
	}
	long := packet(0x82, []byte{0, 1}, bytes.Repeat(append(str("abc"), 0), MaxHeld/5))
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(connect3, long)))
	if p := packets[1]; p.Err != ErrTooLong || !p.Partial || len(p.Filters) != maxItems {
		t.Errorf("%v, partial %v, %d filters", p.Err, p.Partial, len(p.Filters))
	}
}

// A client that counts the length of its sign-in packet wrong: what is left of
// the packet must not come out as the next one.
func TestSecretBehindATooShortLength(t *testing.T) {
	const secret = "0MyPass-202612-5pbP=30x8" // its letters are headers of packets too
	auth := slices.Concat([]byte{0x15}, str("X"), []byte{0x16}, str(secret))
	auth = append([]byte{byte(len(auth))}, auth...)
	for name, tc := range map[string]struct {
		dir   Direction
		open  []byte
		type_ byte
		body  []byte
	}{
		"CONNECT": {Up, nil, 0x10, slices.Concat(str("MQTT"), []byte{4, 0xc2, 0, 60}, str("c"), str("shop"), str(secret))},
		"AUTH":    {Up, connect5, 0xf0, append([]byte{0x18}, auth...)},
		"CONNACK": {Down, nil, 0x20, append([]byte{0, 0}, auth...)},
	} {
		for n := 1; n < len(tc.body); n++ {
			var l Link
			if tc.dir == Down {
				readAll(t, &l, Up, bytes.NewReader(connect5))
			}
			in := slices.Concat(tc.open, []byte{tc.type_, byte(n)}, tc.body)
			packets, passed := readAll(t, &l, tc.dir, bytes.NewReader(in))
			if !bytes.Equal(passed, in) {
				t.Fatalf("%s, length %d: other bytes went on", name, n)
			}
			for i, p := range packets {
				if i > 0 && packets[i-1].Err != nil && (p.Type != Unreadable || p.Head != nil) {
					t.Errorf("%s, length %d: %s %q is read after the fault", name, n, p.Type, p.Head)
				}
				all := strings.Join([]string{string(p.Head), p.Topic, string(p.Content)}, "|")
				for i := 0; i+4 <= len(secret); i++ {
					if strings.Contains(all, secret[i:i+4]) {
						t.Errorf("%s, length %d instead of %d: %q is in %s %q", name, n, len(tc.body), secret[i:i+4], p.Type, all)
						break
					}
				}
			}
		}
	}
}

func TestManySecretsTakeNoMemory(t *testing.T) {
	n := (MaxHeld - 64) / 3
	size := []byte{byte(n*3)&0x7f | 0x80, byte(n*3>>7)&0x7f | 0x80, byte(n * 3 >> 14)}
	in := slices.Concat(connect5, packet(0x30, str("a"), size, bytes.Repeat([]byte{0x16, 0, 0}, n)))
	r := new(Link).Reader(Up, bytes.NewReader(in))
	_, _ = r.Next()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	p, err := r.Next()
	runtime.ReadMemStats(&b)
	if err != nil || p.Err != nil {
		t.Fatal(err, p.Err)
	}
	if took := b.TotalAlloc - a.TotalAlloc; took > 8<<20 {
		t.Errorf("%d MB for a packet of 1 MB", took>>20)
	}
}

// A faulty packet that gives a number anew: the old topic would be a wrong one.
func TestAliasOfAFaultyPacket(t *testing.T) {
	say := func(topic string, props ...byte) []byte {
		return packet(0x30, str(topic), []byte{byte(len(props))}, props, []byte("x"))
	}
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(connect5,
		say("a", 0x23, 0, 1), say("k", 0x23, 0, 2), say("b", 0x23, 0, 1, 0x7f), say("", 0x23, 0, 1), say("", 0x23, 0, 2),
		// Here the fault stands before the number.
		say("b", 0x7f, 0x23, 0, 2), say("", 0x23, 0, 2),
		// And here in the number itself.
		say("d", 0x23, 0, 4), packet(0x30, str("b"), []byte{2, 0x23, 0}), say("", 0x23, 0, 4))))
	for i, want := range map[int]string{4: "", 5: "k", 7: "", 10: ""} {
		if p := packets[i]; p.Topic != want || (p.Err == errAlias) != (want == "") {
			t.Errorf("%d: topic %q, %v; want %q", i, p.Topic, p.Err, want)
		}
	}
}

// A user property behind the fault was not read, so its name is not known.
func TestSecretBehindAFault(t *testing.T) {
	sized := func(parts ...[]byte) []byte { b := bytes.Join(parts, nil); return append([]byte{byte(len(b))}, b...) }
	key := slices.Concat([]byte{0x26}, str("api_key"), str(secret))
	short := slices.Concat([]byte{0x03, 0, 4}, []byte("тест")) // its length counted in characters
	noID := packet(0x32, str("a"), []byte{0, 0, 0}, []byte("x"))
	for name, in := range map[string][]byte{
		"unknown property":        packet(0x30, str("a"), sized([]byte{0x7f}, key), []byte("x")),
		"short content type":      packet(0x30, str("a"), sized(short, key), []byte("x")),
		"PUBLISH, no number":      packet(0x32, str("a"), []byte{0, 0}, sized(key), []byte("x")),
		"SUBSCRIBE, no number":    packet(0x82, []byte{0, 0}, sized(key), str("a"), []byte{0}),
		"PUBACK, no number":       packet(0x40, []byte{0, 0, 0}, sized(key)),
		"DISCONNECT, unknown one": packet(0xe0, []byte{0}, sized([]byte{0x7f}, key)),
	} {
		packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(connect5, in, noID, noID, []byte{0xc0, 0})))
		if p := packets[1]; p.Err == nil || !slices.Equal(p.Hidden, []string{"unreadable rest"}) {
			t.Errorf("%s: %v, hidden %v", name, p.Err, p.Hidden)
		}
		leaks(t, packets, secret)
		// Faults without a secret in sight do not end the reading.
		if len(packets) != 5 || packets[3].Err != errNoID || packets[4].Type != Pingreq {
			t.Errorf("%s: %d packets", name, len(packets))
		}
	}
}

// What comes after a sign-in whose password was longer than its length.
func TestRestOfAPassword(t *testing.T) {
	const long = "магазинная1я23456789" // its rest is a PUBLISH of 821 205 bytes
	hello := func(length int, password string) []byte {
		return packet(0x10, str("MQTT"), []byte{4, 0xc2, 0, 60}, str("c"), str("shop"), []byte{0, byte(length)}, []byte(password)[:length])
	}
	n := utf8.RuneCountInString(long)
	traffic := bytes.Repeat(packet(0x30, str("shop/orders"), []byte("order 1 paid")), 40_000)
	for name, in := range map[string][]byte{
		"filled up by traffic": slices.Concat(hello(n, long), []byte(long)[n:], traffic),
		"no length at all":     slices.Concat(hello(0, ""), []byte("0815-geheim-0815-geheim")),
	} {
		packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(in))
		if !bytes.Equal(passed, in) {
			t.Fatalf("%s: other bytes went on", name)
		}
		if p := packets[1]; p.Type != Unreadable || p.Head != nil {
			t.Errorf("%s: then %s, head %.30q, topic %.30q", name, p.Type, p.Head, p.Topic)
		}
	}
}

// What is not passed on is dropped, whole.
func TestDroppedPacket(t *testing.T) {
	in := slices.Concat(connect3, packet(0x30, str("big"), make([]byte, 2*MaxHeld)), []byte{0xc0, 0})
	r := new(Link).Reader(Up, bytes.NewReader(in))
	for _, want := range []Type{Connect, Publish, Pingreq} {
		if p, err := r.Next(); err != nil || p.Type != want {
			t.Fatalf("%v, %v, want %s", p, err, want)
		}
	}
	if err := r.Pass(brokenWriter{}); err != io.ErrClosedPipe {
		t.Errorf("a closed other side is %v", err)
	}
}

// leaks fails when three bytes of the secret stand in any field of a packet.
func leaks(t *testing.T, packets []*Packet, secret string) {
	t.Helper()
	for _, p := range packets {
		texts := []string{string(p.Head), p.Topic, string(p.Content), string(p.Codes)}
		for _, f := range p.Filters {
			texts = append(texts, f.Name)
		}
		if p.Connect != nil {
			texts = append(texts, p.Connect.ClientID, p.Connect.Username)
		}
		for _, prop := range p.Props {
			texts = append(texts, prop.Name, prop.Text)
		}
		all := strings.Join(texts, "|")
		for i := 0; i+3 <= len(secret); i++ {
			if strings.Contains(all, secret[i:i+3]) {
				t.Errorf("%q of %q is in %s: %q", secret[i:i+3], secret, p.Type, all)
				return
			}
		}
	}
}

// A client that counts lengths in characters: its CONNECT is without a fault,
// and the end of the password comes as the next packet.
func TestPasswordCountedInCharacters(t *testing.T) {
	short := func(s string) []byte {
		n := utf8.RuneCountInString(s)
		return append([]byte{byte(n >> 8), byte(n)}, s...)
	}
	for _, secret := range []string{"пароль-магазина", "Зима-2026-склад", "секретнаяфраза", "ключ-от-базы-данных", "0пароль",
		"Straße-Köln-0815", "märz-pässe-ü0123456", "密码密码密码密码", "пароль@\x02ab", "ппп0\x03\x00\x01a", "éé\x90\x03\x00\x01x"} {
		for level, extra := range map[byte][]byte{4: nil, 5: {0}} {
			for name, then := range map[string][]byte{"end": nil, "more": slices.Concat(packet(0x82, []byte{0, 1}, str("shop/#"), []byte{0}), []byte{0xc0, 0})} {
				body := slices.Concat(str("MQTT"), []byte{level, 0xc2, 0, 60}, extra, str("c"), str("shop"), short(secret))
				n := len(body) - (len(secret) - utf8.RuneCountInString(secret))
				in := slices.Concat([]byte{0x10, byte(n)}, body, then)
				packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(in))
				if !bytes.Equal(passed, in) {
					t.Fatalf("%q %s: other bytes went on", secret, name)
				}
				if packets[0].Err != nil || len(packets) < 2 {
					t.Fatalf("%q %s: %d packets, %v", secret, name, len(packets), packets[0].Err)
				}
				if p := packets[1]; p.Type != Unreadable || p.Head != nil || !slices.Equal(p.Hidden, []string{"unreadable rest"}) {
					t.Errorf("%q %s: then %s, %v, head %q, hidden %v", secret, name, p.Type, p.Err, p.Head, p.Hidden)
				}
				leaks(t, packets, secret)
			}
		}
	}
	// A clean packet after the sign-in ends the caution.
	bad := packet(0x82, []byte{0, 1}, str("a"), []byte{3})
	signIn := packet(0x10, str("MQTT"), []byte{4, 0xc2, 0, 60}, str("c"), str("shop"), str("пароль"))
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(signIn, []byte{0xc0, 0}, bad, []byte{0xc0, 0})))
	if len(packets) != 4 || packets[2].Err != errFlags || packets[2].Head == nil || packets[3].Type != Pingreq {
		t.Errorf("a later fault stops the reading: %d packets", len(packets))
	}
}

func TestUserPropertyWithASecret(t *testing.T) {
	pair := func(name, value string) []byte { return slices.Concat([]byte{0x26}, str(name), str(value)) }
	sized := func(b []byte) []byte { return append([]byte{byte(len(b))}, b...) }
	in := packet(0x30, str("a"), sized(slices.Concat(pair("trace", "ab12"), pair("api_key", secret))), []byte("x"))
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(connect5, in)))
	p := packets[1]
	if want := (Props{{ID: UserProperty, Name: "trace", Text: "ab12"}, {ID: UserProperty, Name: "api_key", Text: "***"}}); p.Err != nil ||
		!slices.Equal(p.Props, want) || !slices.Equal(p.Hidden, []string{"user property"}) || string(p.Content) != "x" {
		t.Errorf("%v, %+v, hidden %v", p.Err, p.Props, p.Hidden)
	}
	leaks(t, packets, secret)

	// The value counted too short, and every other way to cut it.
	wrong := slices.Concat([]byte{0x26}, str("api_key"), []byte{0, 4}, []byte(secret))
	for n := 1; n <= len(wrong); n++ {
		for _, typ := range []byte{0x30, 0xe0} {
			head := str("a")
			if typ == 0xe0 {
				head = []byte{0}
			}
			body := slices.Concat(head, []byte{byte(n)}, wrong)
			packets, passed := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(connect5, packet(typ, body))))
			if !bytes.HasSuffix(passed, body) {
				t.Fatal("other bytes went on")
			}
			if packets[1].Err != nil {
				leaks(t, packets, secret)
			}
		}
	}
}

func TestSecretsPastTheHead(t *testing.T) {
	pad := slices.Concat([]byte{0x26}, str("k"), str(strings.Repeat("v", 600)))
	for name, props := range map[string][]byte{
		"after an empty one": slices.Concat([]byte{0x16, 0, 0}, pad, []byte{0x16}, str(secret)),
		"alone":              slices.Concat(pad, []byte{0x16}, str(secret)),
	} {
		size := []byte{byte(len(props)) | 0x80, byte(len(props) >> 7)}
		in := packet(0x10, str("MQTT"), []byte{5, 0xc2, 0, 60}, size, props, str("c"), str("u"), str(secret))
		packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(in))
		if p := packets[0]; p.Err != nil || !slices.Equal(p.Hidden, []string{"authentication data", "password"}) {
			t.Errorf("%s: %v, hidden %v", name, p.Err, p.Hidden)
		}
		leaks(t, packets, secret)
	}
}

// 3.1 leaves the lowest flag of CONNECT unused, 3.1.1 forbids it.
func TestLowestFlagOfConnect(t *testing.T) {
	ping := []byte{0xc0, 0}
	old := packet(0x10, str("MQIsdp"), []byte{3, 3, 0, 60}, str("c"))
	packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(old, ping)))
	if packets[0].Err != nil || packets[0].Connect.ClientID != "c" || packets[1].Type != Pingreq {
		t.Errorf("3.1: %v, then %s", packets[0].Err, packets[1].Type)
	}
	for want, in := range map[error][]byte{
		errFlags:   packet(0x10, str("MQTT"), []byte{4, 3, 0, 60}, str("c")),
		errVersion: packet(0x10, str("MQTT"), []byte{6, 2, 0, 60}, str("c")),
	} {
		packets, _ := readAll(t, &Link{}, Up, bytes.NewReader(slices.Concat(in, ping)))
		if packets[0].Err != want || packets[1].Type != Unreadable {
			t.Errorf("%v, want %v, then %s", packets[0].Err, want, packets[1].Type)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// Any bytes in, the same bytes out, however they are cut into reads.
func FuzzReader(f *testing.F) {
	for _, name := range []string{"mqtt311.jsonl", "mqtt5.jsonl"} {
		var up, down []byte
		for _, c := range readCaught(f, name) {
			if c.Link != 2 {
				continue
			}
			if c.Dir == "up" {
				up = append(up, unhex(f, c.Hex)...)
			} else {
				down = append(down, unhex(f, c.Hex)...)
			}
		}
		f.Add(up, false, true)
		f.Add(down, true, true)
	}
	f.Add([]byte("GET / HTTP/1.1\r\n\r\n"), false, false)
	f.Add(slices.Concat(connect5, packet(0x82, []byte{0, 1, 0, 0, 9})), false, true)
	f.Fuzz(func(t *testing.T, in []byte, down, five bool) {
		dir := Up
		if down {
			dir = Down
		}
		before := bytes.Clone(in)
		packets, passed := readAll(t, fuzzLink(down, five), dir, bytes.NewReader(in))
		if !bytes.Equal(passed, before) {
			t.Fatalf("in %x, out %x", before, passed)
		}
		size := 0
		for _, p := range packets {
			if p.Err != ErrCut {
				size += int(p.Size)
			}
			if len(p.Head) > headLen || len(p.Filters) > maxItems || len(p.Props) > maxItems {
				t.Fatalf("too much is kept: %+v", p)
			}
		}
		if last := len(packets) - 1; last >= 0 && packets[last].Err != ErrCut && size != len(in) {
			t.Fatalf("the packets have %d bytes, %d came", size, len(in))
		}
		again, _ := readAll(t, fuzzLink(down, five), dir, iotest.OneByteReader(bytes.NewReader(in)))
		if len(again) != len(packets) {
			t.Fatalf("%d packets, %d when read byte by byte", len(packets), len(again))
		}
		for i := range packets {
			a, b := *packets[i], *again[i]
			if a.Type == Unreadable { // its head is what had come by then
				a.Head, b.Head = nil, nil
			}
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("%+v, byte by byte %+v", a, b)
			}
		}
	})
}

// fuzzLink is a link whose CONNECT, on the way down, was read already.
func fuzzLink(down, five bool) *Link {
	l := &Link{}
	if down {
		l.version.Store(4)
		if five {
			l.version.Store(5)
		}
	}
	return l
}
