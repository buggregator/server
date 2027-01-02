package mqtt

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	lib "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// What the broker keeps in memory, where all of it lives. A subscriber that
// does not keep up loses messages; it never holds up those who publish.
const (
	maxPacket   = mqttwire.MaxHeld // a longer one ends the connection
	maxLevels   = 128              // of a topic
	maxFilters  = 1000             // of one client
	maxSessions = 2000             // over it, those away the longest are forgotten
	sessionTime = 24 * time.Hour   // how long a session waits for its client

	maxUnsent    = 16 << 20 // bytes on their way to one client
	maxUnsentAll = 64 << 20 // to all: over it a client may have minShare, and the message that passes it
	maxKept      = 8 << 20  // bytes of QoS 1 and 2 without an answer, of one session
	maxKeptAll   = 64 << 20
	minShare     = 256 << 10
	keptCost     = 1 << 10 // of a kept message beside its content

	// Wills that wait for their delay, of clients that are gone. One that there
	// is no room for is sent at once. None waits longer than a session.
	maxDelayed    = 256 << 10 // bytes of one client
	maxDelayedAll = 16 << 20

	maxRetained      = 10_000
	maxRetainedBytes = 64 << 20

	// maxWaiting is how many messages for one client the library may hold
	// before they are bytes. Who publishes waits for it: it takes no longer
	// than writing to memory.
	maxWaiting = 32

	// noExpiry marks a message without an end, in seconds.
	noExpiry = 1 << 30
)

// ownBroker is Buggregator's own, for apps that have no other. It stands behind
// the front like any other broker. This is the only file that knows the library.
type ownBroker struct {
	ctx                context.Context // done: Buggregator stops
	server             *lib.Server
	username, password string

	wills *packets.Packets // of the library, those that wait for their delay

	links                 sync.WaitGroup
	unsent, kept, delayed atomic.Int64
	warned                atomic.Int64

	mu            sync.Mutex
	retained      map[string]int // size by topic
	retainedBytes int
}

func newOwnBroker(ctx context.Context, username, password string) (*ownBroker, error) {
	b := &ownBroker{ctx: ctx, username: username, password: password, retained: map[string]int{}}
	can := *lib.DefaultServerCapabilities
	can.MaximumPacketSize = maxPacket
	can.MaximumTopicFilterDepth = maxLevels
	can.MaximumSessionExpiryInterval = uint32(sessionTime / time.Second)
	can.MaximumMessageExpiryInterval = noExpiry
	// One more than links may publish at once: the queue is never full.
	can.MaximumClientWritesPending = maxWaiting + maxLinks + 1
	can.ReceiveMaximum = math.MaxUint16 // under it a 3.1.1 app that sends much at once is cut off
	can.TopicAliasMaximum = 100         // each holds a topic of up to 64 KB
	can.Compatibilities.NoInheritedPropertiesOnAck = true
	// The library logs whole packets, passwords too.
	b.server = lib.New(&lib.Options{Capabilities: &can, Logger: slog.New(slog.DiscardHandler), SysTopicResendInterval: 10})
	if err := b.server.AddHook(&hook{b: b}, nil); err != nil {
		return nil, err
	}
	// The library tells nobody how much is in there.
	wills := reflect.ValueOf(b.server).Elem().FieldByName("loop")
	if wills.Kind() == reflect.Pointer {
		wills = wills.Elem().FieldByName("willDelayed")
	}
	if !wills.IsValid() || wills.Type() != reflect.TypeFor[*packets.Packets]() {
		return nil, errors.New("the library keeps delayed wills in another way")
	}
	b.wills = (*packets.Packets)(unsafe.Pointer(wills.Pointer()))
	if err := b.server.Serve(); err != nil {
		return nil, err
	}
	b.links.Go(func() {
		for tick := time.NewTicker(time.Second); ; {
			select {
			case <-ctx.Done():
				tick.Stop()
				return
			case <-tick.C:
				b.recount()
			}
		}
	})
	return b, nil
}

// recount corrects what is kept for all. The library may count a message for a
// client that it has dropped already, and nobody takes that off again. It does
// not tell either that a delayed will is sent, or dropped for a client is back.
func (b *ownBroker) recount() {
	var all int64
	for _, cl := range b.server.Clients.GetAll() {
		if s := sessionOf(cl); s != nil {
			s.mu.Lock()
			all += int64(s.size)
			s.mu.Unlock()
		}
	}
	b.kept.Store(all)
	var wills int64
	for _, p := range b.wills.GetAll() {
		wills += int64(held(p.TopicName, p.Payload, p.Properties) + keptCost)
	}
	b.delayed.Store(wills)
}

// connect opens a connection to the broker.
func (b *ownBroker) connect() net.Conn {
	app, own := net.Pipe()
	out := &outbox{all: &b.unsent}
	out.more.L = &out.mu
	// Without it, who says nothing at all would stay for ever. CONNECT sets another.
	_ = own.SetDeadline(time.Now().Add(30 * time.Second))
	b.links.Go(func() {
		conn := &brokerSide{Conn: own, out: out}
		defer conn.Close()
		defer func() {
			if p := recover(); p != nil { // in a packet the library cannot read
				slog.Error("mqtt: the broker ends a connection", "panic", p)
			}
		}()
		if err := b.server.EstablishConnection("front", conn); err != nil {
			slog.Debug("mqtt: a connection to the broker has ended", "err", err)
		}
	})
	return &appSide{Conn: app, out: out}
}

// close ends the broker when all its connections are ended. Wills are not
// sent: nobody is there to get them.
func (b *ownBroker) close() {
	b.links.Wait()
	_ = b.server.Close()
}

// missed tells in the log that a client got less than it asked for.
func (b *ownBroker) missed(why, client string) {
	now, last := time.Now().Unix(), b.warned.Load()
	if now-last >= 10 && b.warned.CompareAndSwap(last, now) {
		slog.Warn("mqtt: "+why, "client", clean(client))
	}
}

// outbox holds what the broker has said and the app has not taken yet. Writing
// never waits.
type outbox struct {
	all *atomic.Int64 // bytes in all outboxes

	mu     sync.Mutex
	more   sync.Cond
	list   [][]byte
	size   int
	closed bool // what is in it can still be read
}

func cost(b []byte) int { return len(b) + 64 }

func (o *outbox) put(b []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return net.ErrClosed
	}
	o.list = append(o.list, b)
	o.size += cost(b)
	o.all.Add(int64(cost(b)))
	o.more.Signal()
	return nil
}

func (o *outbox) take(to []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(o.list) == 0 {
		if o.closed {
			return 0, io.EOF
		}
		o.more.Wait()
	}
	first := o.list[0]
	n := copy(to, first)
	if n < len(first) {
		o.list[0] = first[n:]
		o.size -= n
		o.all.Add(-int64(n))
		return n, nil
	}
	o.list[0] = nil
	o.list = o.list[1:]
	o.size -= cost(first)
	o.all.Add(-int64(cost(first)))
	return n, nil
}

// close takes no more. drop forgets what nobody will read.
func (o *outbox) close(drop bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	if drop {
		o.all.Add(-int64(o.size))
		o.list, o.size = nil, 0
	}
	o.more.Broadcast()
}

// full tells that the app does not keep up.
func (o *outbox) full() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.size >= maxUnsent || o.size >= minShare && o.all.Load() >= maxUnsentAll
}

// brokerSide is the end of a connection that the library has.
type brokerSide struct {
	net.Conn
	out    *outbox
	closed atomic.Bool // by the broker
}

// Write gets one whole packet.
func (c *brokerSide) Write(b []byte) (int, error) {
	// 3.1.1 has no goodbye of a broker, and apps take it for a fault.
	if len(b) == 2 && b[0] == byte(mqttwire.Disconnect)<<4 {
		return len(b), nil
	}
	return len(b), c.out.put(append([]byte(nil), b...))
}

func (c *brokerSide) Close() error {
	c.closed.Store(true)
	c.out.close(false)
	return c.Conn.Close()
}

// appSide is the end that the front has.
type appSide struct {
	net.Conn
	out *outbox
}

func (c *appSide) Read(b []byte) (int, error) { return c.out.take(b) }
func (c *appSide) CloseWrite() error          { return c.Conn.Close() }

func (c *appSide) Close() error {
	c.out.close(true)
	return c.Conn.Close()
}

// SetDeadline is for the end of a connection: nothing is read after it.
func (c *appSide) SetDeadline(t time.Time) error {
	time.AfterFunc(time.Until(t), func() { c.out.close(true) })
	return c.Conn.SetDeadline(t)
}

// session is what the broker counts for a client. A client that comes back
// gets a new one, and what was kept for it is counted there.
type session struct {
	out         *outbox
	waiting     reflect.Value // the queue of the library
	subscribing atomic.Bool
	isBack      atomic.Bool // on another connection, so this one leaves no will
	willWaits   bool

	mu   sync.Mutex
	kept map[uint16]int // size of QoS 1 and 2 without an answer, by number
	size int
	left time.Time
}

func sessionOf(cl *lib.Client) *session {
	s, _ := cl.Ext["session"].(*session)
	return s
}

// hook is where the library asks.
type hook struct {
	lib.HookBase
	b *ownBroker
}

func (h *hook) ID() string { return "buggregator" }

func (h *hook) Provides(what byte) bool {
	switch what {
	case lib.OnPacketRead, lib.OnConnect, lib.OnConnectAuthenticate, lib.OnACLCheck, lib.OnDisconnect, lib.OnSubscribe, lib.OnSubscribed, lib.OnPacketEncode,
		lib.OnPublish, lib.OnWill, lib.OnRetainMessage, lib.OnRetainedExpired, lib.OnQosPublish, lib.OnQosComplete, lib.OnQosDropped:
		return true
	}
	return false
}

func (h *hook) Init(any) error { return nil }
func (h *hook) Stop() error    { return nil }

// OnPacketRead lets in who sends an empty password, as an app does whose
// settings are empty, or an empty will. The library takes both for a fault.
func (h *hook) OnPacketRead(_ *lib.Client, p packets.Packet) (packets.Packet, error) {
	if c := &p.Connect; p.FixedHeader.Type == packets.Connect {
		c.ClientIdentifier = strings.Clone(c.ClientIdentifier) // see small
		c.PasswordFlag = len(c.Password) > 0
		if c.WillFlag && len(c.WillPayload) == 0 {
			h.b.missed("a will without a content is not kept", c.ClientIdentifier)
			c.WillFlag, c.WillQos, c.WillRetain = false, 0, false
		}
	}
	return p, nil
}

func (h *hook) OnConnect(cl *lib.Client, _ packets.Packet) error {
	// Half as much again does not fit into the 16 bits of the library, and the
	// connection would end at once.
	cl.State.Keepalive = min(cl.State.Keepalive, math.MaxUint16/3*2)
	// Topics by number outlive their connection in the library.
	cl.Properties.Props.TopicAliasMaximum = 0
	h.small(cl)
	cl.Ext["session"] = &session{out: cl.Net.Conn.(*brokerSide).out, kept: map[uint16]int{},
		waiting: reflect.ValueOf(cl).Elem().FieldByName("State").FieldByName("outbound")}
	return nil
}

// small lets go of the packet the client signed in with, up to 1 MB: all that
// the library reads from it is a part of its bytes, and a session stays long.
func (h *hook) small(cl *lib.Client) {
	props, w := &cl.Properties.Props, &cl.Properties.Will
	cl.Properties.Username, props.User, props.AuthenticationData = nil, nil, nil
	props.AuthenticationMethod = strings.Clone(props.AuthenticationMethod) // CONNACK repeats it
	w.TopicName, w.Payload = strings.Clone(w.TopicName), bytes.Clone(w.Payload)
	w.ContentType, w.ResponseTopic = strings.Clone(w.ContentType), strings.Clone(w.ResponseTopic)
	users := make([]packets.UserProperty, len(w.User))
	for i, u := range w.User {
		users[i] = packets.UserProperty{Key: strings.Clone(u.Key), Val: strings.Clone(u.Val)}
	}
	w.User = users
}

func (h *hook) OnConnectAuthenticate(_ *lib.Client, p packets.Packet) bool {
	same := func(want string, got []byte) bool { return subtle.ConstantTimeCompare([]byte(want), got) == 1 }
	name := h.b.username == "" || same(h.b.username, p.Connect.Username)
	return same(h.b.password, p.Connect.Password) && name || h.b.username == "" && h.b.password == ""
}

// OnACLCheck is asked before a subscription, and before each message to a
// client. Everybody may do everything; it says no to what there is no room for.
func (h *hook) OnACLCheck(cl *lib.Client, _ string, write bool) bool {
	s := sessionOf(cl)
	switch {
	case write:
		return h.b.ctx.Err() == nil && (s == nil || !s.isBack.Load()) // no wills when all connections are ended
	case s == nil:
		return false
	case s.subscribing.Load():
		return cl.State.Subscriptions.Len() < maxFilters
	}
	if !cl.Closed() {
		if s.out.full() {
			h.b.missed("an app reads too slowly and misses messages", cl.ID)
			return false
		}
		for end := time.Now().Add(time.Second); s.waiting.Len() >= maxWaiting && !cl.Closed(); time.Sleep(20 * time.Microsecond) {
			if time.Now().After(end) {
				h.b.missed("the broker is too busy, messages are lost", cl.ID)
				return false
			}
		}
	}
	s.mu.Lock()
	size := s.size
	s.mu.Unlock()
	if size >= maxKept || size >= minShare && h.b.kept.Load() >= maxKeptAll {
		h.b.missed("too many messages wait for an answer of an app or for its return, it misses the new ones", cl.ID)
		return false
	}
	return true
}

func (h *hook) OnSubscribe(cl *lib.Client, p packets.Packet) packets.Packet {
	sessionOf(cl).subscribing.Store(true)
	return p
}

func (h *hook) OnSubscribed(cl *lib.Client, _ packets.Packet, _ []byte, _ []int) {
	sessionOf(cl).subscribing.Store(false)
}

func (h *hook) OnPacketEncode(cl *lib.Client, p packets.Packet) packets.Packet {
	switch p.FixedHeader.Type {
	case packets.Publish:
		if p.Expiry-p.Created == noExpiry { // whoever published it gave none
			p.Properties.MessageExpiryInterval = 0
		}
	case packets.Connack:
		cl.Properties.Props.AuthenticationMethod = "" // p has it
		if p.ReasonCode == 0 {
			p.Properties.MaximumPacketSize = maxPacket
		}
	case packets.Suback:
		for i, code := range p.ReasonCodes {
			if code == packets.ErrNotAuthorized.Code { // OnACLCheck had no room
				p.ReasonCodes[i] = packets.ErrQuotaExceeded.Code
			}
		}
	}
	return p
}

// OnDisconnect is called when the client is gone, forgotten: with its session.
func (h *hook) OnDisconnect(cl *lib.Client, _ error, forgotten bool) {
	s := sessionOf(cl)
	if s == nil || forgotten {
		return
	}
	s.mu.Lock()
	s.left = time.Now()
	s.mu.Unlock()
	if h.b.server.Clients.Len() > maxSessions {
		h.b.forget()
	}
}

// forget drops the session of the client that is away the longest.
func (b *ownBroker) forget() {
	var oldest *lib.Client
	var since time.Time
	for _, cl := range b.server.Clients.GetAll() {
		s := sessionOf(cl)
		if s == nil || !cl.Closed() {
			continue
		}
		s.mu.Lock()
		left := s.left
		s.mu.Unlock()
		if !left.IsZero() && (oldest == nil || left.Before(since)) {
			oldest, since = cl, left
		}
	}
	if oldest != nil && b.server.Clients.CompareAndDelete(oldest.ID, oldest) {
		b.server.UnsubscribeClient(oldest)
		oldest.ClearInflights(math.MaxInt64, 0)
	}
}

// held is about what a message takes in memory, without keptCost. The library
// keeps the properties of 5.0 too.
func held(topic string, content []byte, p packets.Properties) int {
	n := len(topic) + len(content) + len(p.ContentType) + len(p.ResponseTopic) + len(p.CorrelationData) + 8*len(p.SubscriptionIdentifier)
	for _, u := range p.User {
		n += len(u.Key) + len(u.Val) + 32 // two strings
	}
	return n
}

// retainedSize is 0 for a message that only takes back the one before.
func retainedSize(topic string, content []byte, p packets.Properties) int {
	if len(content) == 0 {
		return 0
	}
	return held(topic, content, p)
}

// keeps tells whether there is room to retain a message.
func (b *ownBroker) keeps(topic string, size int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	had, known := b.retained[topic]
	return size == 0 || (known || len(b.retained) < maxRetained) && b.retainedBytes-had+size+keptCost <= maxRetainedBytes
}

func (b *ownBroker) setRetained(topic string, size int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.retainedBytes -= b.retained[topic]
	delete(b.retained, topic)
	if size > 0 {
		b.retained[topic] = size + keptCost
		b.retainedBytes += size + keptCost
	}
}

// OnPublish lets every message through; one too many to retain is only passed on.
func (h *hook) OnPublish(cl *lib.Client, p packets.Packet) (packets.Packet, error) {
	if p.FixedHeader.Retain && !h.b.keeps(p.TopicName, retainedSize(p.TopicName, p.Payload, p.Properties)) {
		h.b.missed("no room to retain more messages", cl.ID)
		p.FixedHeader.Retain = false
	}
	return p, nil
}

// takenOver is the client that came back on another connection while this one
// was open, nil: none did.
func (b *ownBroker) takenOver(cl *lib.Client) *lib.Client {
	if !cl.Net.Conn.(*brokerSide).closed.Load() {
		return nil // the app has ended it
	}
	cl.Stop(nil) // whoever is at it says why first
	if cl.StopCause() != error(packets.ErrSessionTakenOver) {
		return nil
	}
	// The new one takes its place a moment after the end of this one.
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(100 * time.Microsecond) {
		if next, ok := b.server.Clients.Get(cl.ID); ok && next != cl {
			return next
		}
	}
	return nil
}

func (h *hook) OnWill(cl *lib.Client, w lib.Will) (lib.Will, error) {
	props := packets.Properties{ContentType: w.ContentType, ResponseTopic: w.ResponseTopic, CorrelationData: w.CorrelationData, User: w.User}
	size := retainedSize(w.TopicName, w.Payload, props)
	if w.Retain && !h.b.keeps(w.TopicName, size) {
		h.b.missed("no room to retain more messages", cl.ID)
		w.Retain = false
	}
	s, will := sessionOf(cl), cl.Properties.Will
	if s.willWaits {
		return w, nil // after a second CONNECT the library asks twice
	}
	// Of a will that is sent now the library reads only the flag and the delay
	// again, and a session must not hold the rest.
	cl.Properties.Will = lib.Will{Flag: w.Flag}
	// The end of the session does not wait. Its time may have changed since.
	will.WillDelayInterval = min(w.WillDelayInterval, cl.Properties.Props.SessionExpiryInterval, uint32(sessionTime/time.Second))
	if will.WillDelayInterval == 0 {
		return w, nil
	}
	if next := h.b.takenOver(cl); next != nil {
		// A session that goes on sends no will, one that ends does.
		s.isBack.Store(!next.Properties.Clean) // OnACLCheck is next
		return w, nil
	}
	size = held(w.TopicName, w.Payload, props) + keptCost
	if size <= maxDelayed {
		if h.b.delayed.Add(int64(size)) <= maxDelayedAll {
			cl.Properties.Will, s.willWaits = will, true
			return w, nil
		}
		h.b.delayed.Add(-int64(size))
	}
	h.b.missed("no room for a will that waits for its delay, it is sent at once", cl.ID)
	return w, nil
}

func (h *hook) OnRetainMessage(_ *lib.Client, p packets.Packet, _ int64) {
	h.b.setRetained(strings.Clone(p.TopicName), retainedSize(p.TopicName, p.Payload, p.Properties))
}

func (h *hook) OnRetainedExpired(topic string) { h.b.setRetained(topic, 0) }

// OnQosPublish is called for a message that is kept until it is answered, and
// again when it is sent again.
func (h *hook) OnQosPublish(cl *lib.Client, p packets.Packet, _ int64, _ int) {
	if s := sessionOf(cl); s != nil && p.FixedHeader.Type == packets.Publish {
		h.b.keep(s, p.PacketID, held(p.TopicName, p.Payload, p.Properties)+keptCost)
	}
}

func (h *hook) OnQosComplete(cl *lib.Client, p packets.Packet) { h.answered(cl, p) }
func (h *hook) OnQosDropped(cl *lib.Client, p packets.Packet)  { h.answered(cl, p) }

func (h *hook) answered(cl *lib.Client, p packets.Packet) {
	// Inbound is a message of the client, with numbers of its own.
	if s := sessionOf(cl); s != nil && !p.Mods.Inbound {
		h.b.keep(s, p.PacketID, 0)
	}
}

func (b *ownBroker) keep(s *session, id uint16, size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	more := size - s.kept[id]
	s.size += more
	b.kept.Add(int64(more))
	if size == 0 {
		delete(s.kept, id)
	} else {
		s.kept[id] = size
	}
}
