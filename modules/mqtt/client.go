package mqtt

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// Who opened a link.
const (
	sourceApp  = "app"
	sourcePage = "page" // Buggregator itself, for who asked its API
)

const (
	sendTime = 5 * time.Second // for a message, signing in included
	idleTime = time.Minute     // after the last message the link is closed
	// heardTime is how long after the answer of the broker its deliveries may
	// come to be named in the answer of the API.
	heardTime = 50 * time.Millisecond
	// maxUnanswered is how many messages may be without an answer on one link.
	maxUnanswered = 10
	maxSendBody   = 6 << 20 // JSON; a message of 1 MiB may need more characters
)

// Codes of 5.0.
const (
	codeTooLarge = 0x95
	codeNoRetain = 0x9a
	codeNoQoS    = 0x9b
)

// notSent is why a message did not get to the broker.
type notSent struct {
	status     int
	kind, text string
}

func (e *notSent) Error() string { return e.text }

func noBroker(format string, args ...any) error {
	return &notSent{http.StatusConflict, "no_broker", fmt.Sprintf(format, args...)}
}

// outgoing is a message to send.
type outgoing struct {
	topic, contentType string
	content            []byte
	qos                byte
	retain             bool
	clear              bool // with a lower qos, when the broker does not take this one
}

// sending is a message on its way through the front and the recorder.
type sending struct {
	put chan struct{} // closed when the recorder has it in its queue
	id  int64         // of the stored message, after a Flush; 0: it is not stored
}

// answer is what the broker said to a message.
type answer struct {
	id   uint16
	code byte
	at   time.Time
}

// ack is how a message ended, in the words of packetRow.answer.
type ack struct {
	state string
	code  byte
	took  time.Duration // 0: no answer
}

func (a ack) json() map[string]any {
	out := map[string]any{"state": a.state, "by": nil, "ms": nil, "code": nil}
	if a.state == "ok" || a.state == "refused" {
		out["by"] = "broker"
	}
	if a.took > 0 {
		out["ms"] = inMs(a.took.Microseconds())
	}
	if a.code != 0 {
		out["code"] = a.code
	}
	return out
}

// sender is Buggregator as a client of the broker. It has one link, opened at
// the first message, which goes through the front like that of an app: so it is
// recorded, and it is the same for both kinds of broker. One message at a time
// is on its way.
type sender struct {
	m    *Module
	name string
	idle time.Duration

	busy    chan struct{} // holds a value while somebody has what follows
	version byte          // 5 until the broker has refused it
	talk    *ownLink
}

func newSender(m *Module) *sender {
	return &sender{m: m, name: "buggregator-" + strings.ToLower(rand.Text()[:4]), idle: idleTime, busy: make(chan struct{}, 1), version: 5}
}

// ownLink is a link that the broker has taken.
type ownLink struct {
	c        net.Conn
	link     *link
	version  byte
	idle     time.Duration
	used     time.Time
	rest     *time.Timer
	lastID   uint16
	late     int // messages without an answer
	mostLate int
	heard    atomic.Int64 // packets from the broker
	unheard  int64        // heard, when the last message without an answer went out

	// What the broker takes.
	qos       byte
	noRetain  bool
	maxPacket int

	answers chan answer
	over    chan struct{} // closed at the end
	code    byte          // that the broker gave for the end, read after it
}

func (t *ownLink) ended() bool {
	select {
	case <-t.over:
		return true
	default:
		return false
	}
}

// silent tells that the broker has said nothing at all since a message without
// an answer went out: the connection may be dead without anybody having ended it.
func (t *ownLink) silent() bool { return t.late > 0 && t.heard.Load() == t.unheard }

func (t *ownLink) bye() {
	t.rest.Stop()
	_ = t.c.SetWriteDeadline(time.Now().Add(time.Second))
	_, _ = t.c.Write([]byte{byte(mqttwire.Disconnect) << 4, 0})
	t.c.Close()
}

// send returns when the broker has answered, or the time is over. Without an
// error the message was sent, or the broker had said that it does not take such.
func (s *sender) send(ctx context.Context, msg outgoing) (*sending, ack, error) {
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	case <-ctx.Done():
		return nil, ack{}, noBroker("the broker does not answer: an earlier message still waits for it")
	}
	for again := false; ; again = true {
		// A link of 3.1.1 may be there only because the broker was starting.
		if t := s.talk; t != nil && !t.ended() && (t.silent() || msg.contentType != "" && t.version < s.version) {
			s.talk = nil
			t.bye()
		}
		if s.talk == nil || s.talk.ended() {
			t, err := s.open(ctx)
			if err != nil {
				return nil, ack{}, err
			}
			s.talk = t
		}
		sent, a, err := s.talk.send(ctx, msg)
		if t := s.talk; t.late >= t.mostLate {
			s.talk = nil
			t.bye()
		} else {
			t.used = time.Now()
			t.rest.Reset(t.idle)
		}
		// The link had ended before all of the message was out.
		if !errors.Is(err, errNotOut) {
			return sent, a, err
		}
		if again || ctx.Err() != nil {
			return nil, ack{}, noBroker("the connection to the broker ended before the message was sent")
		}
	}
}

// rest closes a link that nobody has used for a while.
func (s *sender) rest(t *ownLink) {
	s.busy <- struct{}{}
	defer func() { <-s.busy }()
	if s.talk == t && time.Since(t.used) >= t.idle {
		s.talk = nil
		t.bye()
	}
}

// open signs in, with 3.1.1 when the broker does not know 5.0. One that ends the
// connection without a word may be an old one or just starting: 5.0 is tried
// again the next time.
func (s *sender) open(ctx context.Context) (*ownLink, error) {
	t, code, err := s.connect(ctx, s.version)
	if tooNew := code == 1 || code == 0x84; s.version == 5 && ctx.Err() == nil && (errors.Is(err, errNoWelcome) || tooNew) {
		older, olderCode, olderErr := s.connect(ctx, 4)
		if older != nil && tooNew {
			s.version = 4
		}
		t, code, err = older, olderCode, olderErr
	}
	switch {
	case errors.Is(err, errNoWelcome) && ctx.Err() == nil:
		return nil, noBroker("the broker ended the connection of Buggregator without a word")
	case errors.Is(err, errNoWelcome):
		return nil, noBroker("the broker does not answer")
	case err != nil:
		return nil, err
	case t != nil:
		return t, nil
	}
	switch code {
	case 3, 0x88:
		if u := s.m.upstream; u != nil {
			u.mu.Lock()
			defer u.mu.Unlock()
			if u.err != "" {
				return nil, noBroker("the broker at %s is not reached (%s)", u.to.Host, u.state)
			}
		}
		return nil, noBroker("the broker is not available now")
	case 4, 5, 0x86, 0x87, 0x8c:
		text := "the broker asks for a login: set MQTT_USERNAME and MQTT_PASSWORD"
		if s.login() {
			text = "the broker does not take the login in MQTT_USERNAME and MQTT_PASSWORD"
		}
		return nil, &notSent{http.StatusConflict, "login_needed", text}
	}
	return nil, &notSent{http.StatusConflict, "broker_refused", fmt.Sprintf("the broker refused the connection of Buggregator (code %d)", code)}
}

// secrets are the name and the password, the longer one first: it may hold the
// other.
func (s *sender) secrets() []string {
	list := slices.DeleteFunc([]string{s.m.cfg.Username, s.m.cfg.Password}, func(s string) bool { return s == "" })
	slices.SortFunc(list, func(a, b string) int { return len(b) - len(a) })
	return list
}

func (s *sender) login() bool { return s.m.cfg.Username+s.m.cfg.Password != "" }

var (
	errNoWelcome = errors.New("no answer to CONNECT")
	errNotOut    = errors.New("the message was not sent")
)

// connect opens a link. Without a link the code tells why the broker refused.
func (s *sender) connect(ctx context.Context, version byte) (*ownLink, byte, error) {
	hello, login := s.hello(version)
	l := &link{addr: "buggregator", at: time.Now(), source: sourcePage, secret: login, secrets: s.secrets()}
	var c net.Conn
	if s.m.front != nil {
		c = s.m.front.join(l)
	}
	if c == nil {
		_, _, why := s.m.listening()
		return nil, 0, noBroker("Buggregator has no broker: its MQTT port is not open (%v)", why)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	wire := &mqttwire.Link{}
	_, _ = wire.Reader(mqttwire.Up, bytes.NewReader(hello)).Next() // tells it the version
	r := wire.Reader(mqttwire.Down, c)
	if _, err := c.Write(hello); err != nil {
		c.Close()
		return nil, 0, errNoWelcome
	}
	p, err := r.Next()
	if err != nil || p.Err != nil || p.Type != mqttwire.Connack {
		c.Close()
		return nil, 0, errNoWelcome
	}
	if code := p.Codes[0]; code != 0 {
		c.Close()
		return nil, code, nil
	}
	t := &ownLink{c: c, link: l, version: version, idle: s.idle, mostLate: maxUnanswered, qos: 2, maxPacket: mqttwire.MaxHeld,
		answers: make(chan answer, maxUnanswered+1), over: make(chan struct{})}
	if v, ok := p.Props.Num(mqttwire.ServerKeepAlive); ok && v > 0 {
		t.idle = min(t.idle, time.Duration(v)*time.Second) // it waits half as long again
	}
	if v, ok := p.Props.Num(mqttwire.ReceiveMaximum); ok {
		t.mostLate = min(t.mostLate, int(v))
	}
	if v, ok := p.Props.Num(mqttwire.MaximumQoS); ok {
		t.qos = byte(v)
	}
	if v, ok := p.Props.Num(mqttwire.RetainAvailable); ok {
		t.noRetain = v == 0
	}
	if v, ok := p.Props.Num(mqttwire.MaximumPacketSize); ok {
		t.maxPacket = min(t.maxPacket, int(v))
	}
	t.rest = time.AfterFunc(t.idle, func() { s.rest(t) })
	t.used = time.Now()
	go t.listen(r)
	return t, 0, nil
}

func (t *ownLink) listen(r *mqttwire.Reader) {
	defer close(t.over)
	defer t.c.Close()
	received := map[uint16]time.Time{} // of QoS 2
	for {
		p, err := r.Next()
		if err != nil {
			return
		}
		t.heard.Add(1)
		if p.Err != nil {
			continue
		}
		a := answer{id: p.ID, at: time.Now()}
		switch p.Type {
		case mqttwire.Puback:
			a.code = p.Codes[0]
		case mqttwire.Pubrec:
			if a.code = p.Codes[0]; a.code < 0x80 {
				received[p.ID] = a.at
				if _, err := t.c.Write(binary.BigEndian.AppendUint16([]byte{byte(mqttwire.Pubrel)<<4 | 2, 2}, p.ID)); err != nil {
					return
				}
				continue
			}
		case mqttwire.Pubcomp:
			at, ok := received[p.ID]
			if !ok {
				continue
			}
			delete(received, p.ID)
			a.at = at // as in the record: until PUBREC
		case mqttwire.Disconnect:
			if len(p.Codes) > 0 {
				t.code = p.Codes[0]
			}
			continue
		default:
			continue
		}
		select {
		case t.answers <- a:
		default: // not ours: more than were sent
		}
	}
}

func (t *ownLink) send(ctx context.Context, msg outgoing) (*sending, ack, error) {
	if msg.contentType != "" && t.version < 5 {
		return nil, ack{}, &notSent{http.StatusConflict, "needs_mqtt5", "the broker speaks MQTT 3.1.1, which has no content_type"}
	}
	if msg.clear {
		msg.qos = min(msg.qos, t.qos)
	}
	if t.lastID++; t.lastID == 0 {
		t.lastID = 1
	}
	raw := publishPacket(t.version, t.lastID, msg)
	// It has said so in its CONNACK, and would end the connection.
	switch {
	case msg.qos > t.qos:
		return nil, ack{state: "refused", code: codeNoQoS}, nil
	case msg.retain && t.noRetain:
		return nil, ack{state: "refused", code: codeNoRetain}, nil
	case len(raw) > t.maxPacket:
		return nil, ack{state: "refused", code: codeTooLarge}, nil
	}

	s := &sending{put: make(chan struct{})}
	stop := context.AfterFunc(ctx, func() { t.c.Close() })
	heard := t.heard.Load()
	began := time.Now()
	t.link.next = s
	_, err := t.c.Write(raw)
	stop()
	if err != nil {
		t.c.Close()
		<-t.over // so that the next one opens another
		return nil, ack{}, errNotOut
	}
	// From here on it is out, and must not be sent again.
	select {
	case <-s.put:
	case <-t.over:
		select {
		case <-s.put:
		default:
			return nil, ack{state: "lost"}, nil
		}
	}
	if msg.qos == 0 {
		return s, ack{state: "none"}, nil
	}
	for {
		select {
		case a := <-t.answers:
			if a.id != t.lastID {
				t.late-- // of one that was given up
				continue
			}
			return s, answered(a.code, a.at.Sub(began)), nil
		case <-t.over:
			for len(t.answers) > 0 { // nobody adds to them any more
				if a := <-t.answers; a.id == t.lastID {
					return s, answered(a.code, a.at.Sub(began)), nil
				}
			}
			if t.code >= 0x80 {
				return s, ack{state: "refused", code: t.code}, nil
			}
			return s, ack{state: "lost"}, nil
		case <-ctx.Done():
			t.late++
			t.unheard = heard
			return s, ack{state: "waiting"}, nil
		}
	}
}

func answered(code byte, took time.Duration) ack {
	a := ack{state: "ok", code: code, took: max(took, time.Microsecond)}
	if code >= 0x80 {
		a.state = "refused"
	}
	return a
}

// hello is CONNECT. login is how many bytes at its end hold name and password.
func (s *sender) hello(version byte) (packet []byte, login int) {
	flags := byte(2) // no session
	var secret []byte
	if s.login() { // 3.1.1 has no password without a name
		flags |= 0x80
		secret = appendText(secret, s.m.cfg.Username)
		if s.m.cfg.Password != "" {
			flags |= 0x40
			secret = appendText(secret, s.m.cfg.Password)
		}
	}
	// Twice as long as the link is ever silent.
	body := binary.BigEndian.AppendUint16(append(appendText(nil, "MQTT"), version, flags), uint16(2*idleTime/time.Second))
	if version == 5 {
		body = append(body, 0) // no properties
	}
	body = append(appendText(body, s.name), secret...)
	return wholePacket(byte(mqttwire.Connect)<<4, body), len(secret)
}

func publishPacket(version byte, id uint16, msg outgoing) []byte {
	first := byte(mqttwire.Publish)<<4 | msg.qos<<1
	if msg.retain {
		first |= 1
	}
	body := appendText(make([]byte, 0, len(msg.topic)+len(msg.contentType)+len(msg.content)+16), msg.topic)
	if msg.qos > 0 {
		body = binary.BigEndian.AppendUint16(body, id)
	}
	if version == 5 {
		var props []byte
		if msg.contentType != "" {
			props = appendText([]byte{byte(mqttwire.ContentType)}, msg.contentType)
		}
		body = append(binary.AppendUvarint(body, uint64(len(props))), props...)
	}
	return wholePacket(first, append(body, msg.content...))
}

// wholePacket puts the header before a body. Lengths of MQTT are varints.
func wholePacket(first byte, body []byte) []byte {
	return append(binary.AppendUvarint([]byte{first}, uint64(len(body))), body...)
}

// appendText adds a text with its length, at most 65535 bytes.
func appendText(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
}

// frame is a packet for the recorder. Of Buggregator's own link it holds no
// login, which is nobody's business, and the message it belongs to.
func (l *link) frame(p *mqttwire.Packet) frame {
	f := frame{link: l, at: time.Now(), packet: stored(p)}
	if l.source != sourcePage {
		return f
	}
	if p.Dir == mqttwire.Down {
		l.mask(f.packet)
		return f
	}
	switch p.Type {
	case mqttwire.Connect:
		if l.secret == 0 {
			break
		}
		f.packet.Head = bytes.Clone(p.Head)
		for i := max(0, int(p.Size)-l.secret); i < len(f.packet.Head); i++ {
			f.packet.Head[i] = '*'
		}
		f.packet.Hidden = []string{"username", "password"}
		if p.Connect != nil {
			c := *p.Connect
			c.Username, c.HasUsername = "", false
			f.packet.Connect = &c
		}
	case mqttwire.Publish:
		f.sending = l.next
	}
	return f
}

// mask hides the login where the broker repeats it, as in the reason of a
// refusal. p is a copy, but its lists are not.
func (l *link) mask(p *mqttwire.Packet) {
	if len(l.secrets) == 0 {
		return
	}
	head := bytes.Clone(p.Head)
	p.Props = slices.Clone(p.Props)
	for _, secret := range l.secrets {
		stars := strings.Repeat("*", len(secret))
		head = bytes.ReplaceAll(head, []byte(secret), []byte(stars))
		if int64(len(head)) < p.Size { // it may end in the middle of it
			for n := min(len(secret)-1, len(head)); n > 0; n-- {
				if bytes.HasSuffix(head, []byte(secret[:n])) {
					copy(head[len(head)-n:], stars)
					break
				}
			}
		}
		for i := range p.Props {
			p.Props[i].Name = strings.ReplaceAll(p.Props[i].Name, secret, stars)
			p.Props[i].Text = strings.ReplaceAll(p.Props[i].Text, secret, stars)
		}
	}
	if !bytes.Equal(head, p.Head) {
		p.Head, p.Hidden = head, append(slices.Clone(p.Hidden), "login")
	}
}

// publish is POST /api/mqtt/publish.
func (m *Module) publish(r *http.Request, _ url.Values) (any, error) {
	in := struct {
		Topic       string  `json:"topic"`
		Text        *string `json:"text"`
		Base64      *string `json:"base64"`
		QoS         *int    `json:"qos"`
		Retain      bool    `json:"retain"`
		ContentType string  `json:"content_type"`
	}{}
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	msg := outgoing{topic: in.Topic, contentType: in.ContentType, qos: 1, retain: in.Retain}
	if in.QoS != nil {
		if *in.QoS < 0 || *in.QoS > 2 {
			return nil, inputError("qos must be 0, 1 or 2")
		}
		msg.qos = byte(*in.QoS)
	}
	if strings.Contains(msg.contentType, "\x00") || len(msg.contentType) > maxText {
		return nil, inputError("content_type cannot be sent: it is too long or has a zero character")
	}
	switch {
	case (in.Text == nil) == (in.Base64 == nil):
		return nil, inputError(`give the content as text or as base64; "text": "" is an empty one`)
	case in.Text != nil:
		msg.content = []byte(*in.Text)
	default:
		content, err := base64.StdEncoding.DecodeString(*in.Base64)
		if err != nil {
			return nil, inputError("base64 cannot be read")
		}
		msg.content = content
	}
	return m.sendOut(r.Context(), msg)
}

// clearRetained is POST /api/mqtt/publish/clear: an empty retained message, as
// the protocol asks.
func (m *Module) clearRetained(r *http.Request, _ url.Values) (any, error) {
	in := struct {
		Topic string `json:"topic"`
	}{}
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	return m.sendOut(r.Context(), outgoing{topic: in.Topic, qos: 1, retain: true, clear: true})
}

func readBody(r *http.Request, to any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxSendBody))
	d.DisallowUnknownFields()
	err := d.Decode(to)
	if err == nil {
		if _, err = d.Token(); err == io.EOF {
			return nil
		}
		err = errors.New("more than one JSON object")
	}
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		return errTooLarge
	}
	return inputError("the body cannot be read: " + err.Error())
}

const maxText = 1<<16 - 1 // bytes of a text in MQTT

var errTooLarge = &notSent{http.StatusRequestEntityTooLarge, "invalid_argument", "the message is too large: 1 MiB with its topic is the most"}

func (m *Module) sendOut(ctx context.Context, msg outgoing) (any, error) {
	if !m.cfg.Publish {
		return nil, &notSent{http.StatusForbidden, "publish_off", "sending is off: mqtt.publish (MQTT_PUBLISH) is false"}
	}
	lower := strings.ToLower(msg.topic)
	switch {
	case msg.topic == "":
		return nil, inputError("topic is missing")
	case strings.ContainsAny(msg.topic, "+#\x00"):
		return nil, inputError("a message goes to one topic: + and # are for subscriptions")
	case len(msg.topic) > maxText:
		return nil, inputError("the topic is too long")
	case m.upstream == nil && (strings.HasPrefix(lower, "$sys") || strings.HasPrefix(lower, "$share")):
		return nil, inputError("topics that begin with $SYS or $share are the broker's own")
	case len(publishPacket(5, 1, msg)) > mqttwire.MaxHeld:
		return nil, errTooLarge
	}
	// Who asked may leave: what has begun goes on.
	ctx = context.WithoutCancel(ctx)
	waits, cancel := context.WithTimeout(ctx, sendTime)
	defer cancel()
	sent, a, err := m.sender.send(waits, msg)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"message": nil, "ack": a.json(), "listeners": []string{}}
	if sent == nil {
		return out, nil
	}
	time.Sleep(heardTime)
	m.queue.Flush()
	if sent.id == 0 {
		return out, nil
	}
	list, _, err := m.messages(ctx, `m.id = ?`, sent.id)
	if err != nil || len(list) == 0 { // deleted a moment ago
		return out, err
	}
	out["message"] = list[0]
	heard := []string{}
	err = m.query(ctx, func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		heard = append(heard, name)
		return err
	}, `SELECT DISTINCT c.name FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id WHERE p.message_id = ? AND p.dir = 'down' ORDER BY c.name`, sent.id)
	out["listeners"] = heard
	return out, err
}
