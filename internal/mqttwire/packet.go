package mqttwire

import (
	"bytes"
	"errors"
	"math"
	"slices"

	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	headLen  = 512
	maxItems = 1000     // of one list: 1 MiB of rubbish is 200 000 properties
	maxNames = 16 << 20 // bytes of topics behind numbers, for one direction
)

// Type is the type of a packet, with the numbers of the protocol.
type Type uint8

const (
	Unreadable Type = iota // reserved in the protocol; here: bytes that are not MQTT
	Connect
	Connack
	Publish
	Puback
	Pubrec
	Pubrel
	Pubcomp
	Subscribe
	Suback
	Unsubscribe
	Unsuback
	Pingreq
	Pingresp
	Disconnect
	Auth
)

var typeNames = [16]string{"unreadable", "CONNECT", "CONNACK", "PUBLISH", "PUBACK", "PUBREC", "PUBREL", "PUBCOMP",
	"SUBSCRIBE", "SUBACK", "UNSUBSCRIBE", "UNSUBACK", "PINGREQ", "PINGRESP", "DISCONNECT", "AUTH"}

func (t Type) String() string { return typeNames[t&15] }

// Packet is what one packet says. It holds no password, no authentication data
// and no user property with the name of a secret. Texts are as they came: a rubbish one may be no valid UTF-8.
type Packet struct {
	Dir  Direction
	Type Type
	Size int64 // on the wire, all of it

	// Head is the first 512 bytes with every secret overwritten by «*», in a
	// faulty 5.0 packet all from the fault on. Hidden names what was overwritten.
	Head   []byte
	Hidden []string

	// Err tells what is wrong with the packet; its bytes are passed on all the
	// same. What was read before the fault stays, but of a packet that signs
	// somebody in only what stands before its first text: after a fault any
	// field may hold the password.
	Err error
	// Partial: a list is longer than 1000, or the content longer than what is
	// held. The rest is not in here.
	Partial bool

	ID    uint16
	Codes []byte // the reason codes: one, or one for each filter
	Props Props  // 5.0

	Connect        *ConnectInfo // CONNECT
	SessionPresent bool         // CONNACK
	Filters        []Filter     // SUBSCRIBE; UNSUBSCRIBE has only names

	// PUBLISH. The topic is the full one, also where the packet has a number.
	Topic       string
	QoS         uint8
	Retain, Dup bool
	Content     []byte
	ContentSize int64
}

// ConnectInfo is how an app signs in.
type ConnectInfo struct {
	Version     uint8 // 3 is 3.1, 4 is 3.1.1, 5 is 5.0
	Clean       bool
	KeepAlive   uint16 // seconds
	ClientID    string
	HasUsername bool
	Username    string
	HasPassword bool
	Will        *Will
}

// Will is what the broker says when the app is gone without a goodbye.
type Will struct {
	Topic   string
	Content []byte
	QoS     uint8
	Retain  bool
	Props   Props
}

// Filter is one line of a subscription.
type Filter struct {
	Name              string
	QoS               uint8
	NoLocal           bool
	RetainAsPublished bool
	RetainHandling    uint8
}

var (
	errShort     = errors.New("the packet ends too early")
	errLeft      = errors.New("bytes are left at the end of the packet")
	errVersion   = errors.New("unknown version of MQTT")
	errFlags     = errors.New("wrong flags")
	errNoID      = errors.New("the packet has no number")
	errNoFilters = errors.New("no topics in it")
	errNoTopic   = errors.New("the topic is empty")
	errAlias     = errors.New("unknown topic alias")
	errProp      = errors.New("unknown property")
	errNumber    = errors.New("a number is too long")
	errOnlyIn5   = errors.New("only MQTT 5.0 has this packet")
)

// read fills p from raw. partly: raw does not hold all of the packet.
func (r *Reader) read(p *Packet, first byte, header int, partly bool) {
	c := &cursor{b: r.raw, at: header}
	r.fields(p, c, first)
	if c.err == nil && c.at < len(c.b) {
		c.fail(errLeft)
	}
	unread := c.err != nil && r.link.version.Load() == 5
	switch {
	case partly && r.err != nil:
		c.err = ErrCut
	case partly && (c.err == errShort || c.err == nil && p.Type != Publish):
		c.err = ErrTooLong
	case partly && c.err == nil:
		p.Partial = true
	}
	p.Partial = p.Partial || c.more
	p.Err = c.err

	p.Head = slices.Clone(r.raw[:min(len(r.raw), headLen)])
	for _, s := range c.secrets {
		if p.Err != nil {
			s.to = len(r.raw)
		}
		p.hide(s.from, s.to, s.name)
	}
	r.secret = len(p.Hidden) > 0 || p.Connect != nil && p.Connect.HasPassword
	if unread {
		// A user property with a secret may stand in what was not read.
		p.hide(c.fault, len(r.raw), "unreadable rest")
	}
	if p.Err == nil {
		return
	}
	switch p.Type {
	case Connect:
		if p.Connect != nil {
			i := p.Connect
			p.Connect = &ConnectInfo{Version: i.Version, Clean: i.Clean, KeepAlive: i.KeepAlive,
				HasUsername: i.HasUsername, HasPassword: i.HasPassword}
		}
	case Connack, Auth:
	default:
		return
	}
	p.Props = nil
	r.spoiled = true
	p.hide(max(header, c.public), len(r.raw), "unreadable rest")
}

func (p *Packet) hide(from, to int, name string) {
	if from >= to {
		return
	}
	for i := from; i < min(to, len(p.Head)); i++ {
		p.Head[i] = '*'
	}
	if !slices.Contains(p.Hidden, name) {
		p.Hidden = append(p.Hidden, name)
	}
}

func (r *Reader) fields(p *Packet, c *cursor, first byte) {
	if p.Type == Connect {
		r.connect(p, c)
		return
	}
	v5 := r.link.version.Load() == 5
	switch p.Type {
	case Connack:
		flags := c.u8()
		p.SessionPresent, p.Codes = flags&1 != 0, []byte{c.u8()}
		c.public = c.at
		// A broker that does not know 5.0 says so in the short form of 3.1.1.
		if v5 && c.at < len(c.b) {
			p.Props = c.props()
		}
	case Publish:
		r.publish(p, c, first, v5)
	case Puback, Pubrec, Pubrel, Pubcomp:
		p.ID = c.id()
		p.Codes = []byte{0}
		if v5 && c.at < len(c.b) {
			p.Codes[0] = c.u8()
			if c.at < len(c.b) {
				p.Props = c.props()
			}
		}
	case Subscribe, Unsubscribe:
		p.ID = c.id()
		if v5 {
			p.Props = c.props()
		}
		if c.err == nil && c.at == len(c.b) {
			c.fail(errNoFilters)
		}
		for c.err == nil && c.at < len(c.b) {
			if f := c.filter(p.Type == Subscribe, v5); c.err == nil && c.room(len(p.Filters)) {
				p.Filters = append(p.Filters, f)
			}
		}
	case Suback, Unsuback:
		p.ID = c.id()
		if v5 {
			p.Props = c.props()
		}
		if v5 || p.Type == Suback {
			codes := c.take(len(c.b) - c.at)
			if c.room(len(codes) - 1) {
				p.Codes = bytes.Clone(codes)
			} else {
				p.Codes = bytes.Clone(codes[:maxItems])
			}
		}
	case Disconnect, Auth:
		if !v5 {
			if p.Type == Auth {
				c.fail(errOnlyIn5)
			}
			return
		}
		p.Codes = []byte{0}
		if c.at < len(c.b) {
			p.Codes[0] = c.u8()
			c.public = c.at
			if c.at < len(c.b) {
				p.Props = c.props()
			}
		}
	}
}

func (r *Reader) connect(p *Packet, c *cursor) {
	name, level := c.text(), c.u8()&0x7f // the high bit is of a broker that is a client of another
	if c.err != nil {
		return
	}
	if !(name == "MQTT" && (level == 4 || level == 5) || name == "MQIsdp" && level == 3) {
		c.fail(errVersion)
		return
	}
	r.link.version.Store(uint32(level))
	flags, keepAlive := c.u8(), c.u16()
	if c.err != nil {
		return
	}
	i := &ConnectInfo{Version: level, Clean: flags&2 != 0, KeepAlive: keepAlive,
		HasUsername: flags&0x80 != 0, HasPassword: flags&0x40 != 0}
	p.Connect = i
	c.public = c.at
	if flags&1 != 0 && level > 3 || flags>>3&3 == 3 || flags&4 == 0 && flags&0x38 != 0 {
		c.fail(errFlags)
		return
	}
	if level == 5 {
		p.Props = c.props()
	}
	i.ClientID = c.text()
	if flags&4 != 0 {
		w := &Will{QoS: flags >> 3 & 3, Retain: flags&0x20 != 0}
		if level == 5 {
			w.Props = c.props()
		}
		w.Topic, w.Content = c.text(), bytes.Clone(c.bin())
		i.Will = w
	}
	if i.HasUsername {
		i.Username = c.text()
	}
	if i.HasPassword {
		c.secret("password")
	}
}

func (r *Reader) publish(p *Packet, c *cursor, first byte, v5 bool) {
	p.QoS, p.Retain, p.Dup = first>>1&3, first&1 != 0, first&8 != 0
	p.Topic = c.text()
	if p.QoS > 0 {
		p.ID = c.id()
	}
	if v5 {
		p.Props = c.props()
	}
	if c.err != nil {
		// The topic behind its number may be a new one, an old one is wrong then.
		if c.aliased {
			r.aliasBytes -= len(r.aliases[c.alias])
			delete(r.aliases, c.alias)
		} else {
			r.aliasBytes = 0
			clear(r.aliases)
		}
		return
	}
	switch {
	case c.aliased && c.alias == 0, c.aliased && p.Topic == "" && r.aliases[c.alias] == "":
		c.fail(errAlias)
	case c.aliased && p.Topic == "":
		p.Topic = r.aliases[c.alias]
	case c.aliased:
		r.learn(c.alias, p.Topic)
	case p.Topic == "":
		c.fail(errNoTopic)
	}
	p.ContentSize = p.Size - int64(c.at)
	p.Content = c.b[c.at:]
	if c.err == nil {
		c.at = len(c.b)
	}
}

// learn keeps the topic behind a number. Without room the number is unknown
// from now on: an old name would be a wrong one.
func (r *Reader) learn(alias uint16, topic string) {
	r.aliasBytes -= len(r.aliases[alias])
	delete(r.aliases, alias)
	if r.aliasBytes+len(topic) <= maxNames {
		r.aliases[alias] = topic
		r.aliasBytes += len(topic)
	}
}

// cursor reads the fields of a packet in order. The first fault stays, and
// everything after it reads as zero.
type cursor struct {
	b       []byte
	at      int
	err     error
	fault   int  // where err was found
	more    bool // a list was longer than what is kept
	public  int  // up to here nothing can be a secret
	secrets []span

	alias   uint16 // of the topic: found also in a list too long to keep
	aliased bool
}

type span struct {
	from, to int
	name     string
}

func (c *cursor) fail(err error) {
	if c.err == nil {
		c.err, c.fault = err, c.at
	}
}

// room tells whether a list of n takes one more.
func (c *cursor) room(n int) bool {
	c.more = c.more || n >= maxItems
	return n < maxItems
}

func (c *cursor) take(n int) []byte {
	if c.err == nil && len(c.b)-c.at < n {
		c.fail(errShort)
	}
	if c.err != nil {
		return nil
	}
	c.at += n
	return c.b[c.at-n : c.at]
}

func (c *cursor) num(n int) (v uint32) {
	for _, b := range c.take(n) {
		v = v<<8 | uint32(b)
	}
	return v
}

func (c *cursor) u8() uint8    { return uint8(c.num(1)) }
func (c *cursor) u16() uint16  { return uint16(c.num(2)) }
func (c *cursor) bin() []byte  { return c.take(int(c.u16())) }
func (c *cursor) text() string { return string(c.bin()) }

func (c *cursor) varint() (v uint32) {
	for shift := 0; shift < 28; shift += 7 {
		b := c.u8()
		v |= uint32(b&0x7f) << shift
		if b < 0x80 {
			return v
		}
	}
	c.fail(errNumber)
	return 0
}

func (c *cursor) id() uint16 {
	id := c.u16()
	if id == 0 {
		c.fail(errNoID)
	}
	return id
}

func (c *cursor) secret(name string) {
	from := c.at + 2
	c.bin()
	c.hidden(from, name)
}

// hidden notes that from here to where the cursor is, or to the end after a
// fault, stands a secret.
func (c *cursor) hidden(from int, name string) {
	to := c.at
	if c.err != nil {
		to = math.MaxInt // its length may be wrong, and more of it follow
	}
	// Past the head there is nothing to overwrite, the name is enough.
	if from < to && (from < headLen || !slices.ContainsFunc(c.secrets, func(s span) bool { return s.name == name })) {
		c.secrets = append(c.secrets, span{from, to, name})
	}
}

// pair reads a user property. The value of one with the name of a secret is
// replaced. After a fault the name may be cut, so all of it is hidden.
func (c *cursor) pair() (name, text string) {
	from := c.at
	name = c.text()
	value := c.at + 2
	text = c.text()
	switch {
	case c.err != nil:
		c.hidden(from, "user property")
		return "", ""
	case secrets.Field(name):
		c.hidden(value, "user property")
		text = secrets.Mark
	}
	return name, text
}

func (c *cursor) filter(options, v5 bool) Filter {
	f := Filter{Name: c.text()}
	if c.err == nil && f.Name == "" {
		c.fail(errNoTopic)
	}
	if options {
		o := c.u8()
		f.QoS = o & 3
		if v5 {
			f.NoLocal, f.RetainAsPublished, f.RetainHandling = o&4 != 0, o&8 != 0, o>>4&3
		}
		if f.QoS == 3 || f.RetainHandling == 3 || o&0xc0 != 0 || !v5 && o > 2 {
			c.fail(errFlags)
		}
	}
	return f
}

func (c *cursor) props() Props {
	n := int(c.varint())
	if c.err != nil {
		return nil
	}
	// Properties that go past the end are read as far as they are there: what
	// has come of a secret has to be found.
	whole, short := c.b, len(c.b)-c.at < n
	if !short {
		c.b = c.b[:c.at+n]
	}
	defer func() { c.b = whole }()
	var out Props
	for c.err == nil && c.at < len(c.b) {
		p := Prop{ID: PropID(c.u8())}
		kind := propKinds[p.ID]
		switch kind {
		case inByte:
			p.Num = c.num(1)
		case inTwo:
			p.Num = c.num(2)
		case inFour:
			p.Num = c.num(4)
		case inVar:
			p.Num = c.varint()
		case inText:
			p.Text = c.text()
		case inPair:
			p.Name, p.Text = c.pair()
		case inSecret:
			c.secret("authentication data")
		default:
			c.fail(errProp)
		}
		if p.ID == TopicAlias && !c.aliased && c.err == nil {
			c.alias, c.aliased = uint16(p.Num), true
		}
		if c.err == nil && c.room(len(out)) {
			out = append(out, p)
		}
	}
	if short {
		c.fail(errShort)
	}
	return out
}
