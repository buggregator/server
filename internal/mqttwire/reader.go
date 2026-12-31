// Package mqttwire reads MQTT 3.1, 3.1.1 and 5.0 off a connection that is
// passed on to somebody else. Whatever comes in goes out byte for byte, be it
// MQTT or not; what was understood of it is a Packet, without the secrets.
package mqttwire

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// MaxHeld is how much of one packet is in memory at most. The rest of a longer
// one streams through Pass.
const MaxHeld = 1 << 20

// Direction is who sent a packet.
type Direction uint8

const (
	Up   Direction = iota // app to broker
	Down                  // broker to app
)

var (
	// ErrCut: the connection ended inside the packet.
	ErrCut = errors.New("the connection ended inside the packet")
	// ErrNotMQTT: from here on this direction is not MQTT, or not any more.
	ErrNotMQTT = errors.New("not MQTT")
	// ErrTooLong: what had to be read of the packet does not end within MaxHeld.
	ErrTooLong = errors.New("the packet is too long to read")
)

// Link is one connection: what its two directions have to know of each other.
type Link struct {
	version atomic.Uint32 // of CONNECT; the broker's packets do not name it
}

// Reader returns the reader of one direction. The two may run at the same
// time; one Reader is for one goroutine.
func (l *Link) Reader(dir Direction, src io.Reader) *Reader {
	return &Reader{link: l, dir: dir, src: bufio.NewReader(src), aliases: map[uint16]string{}}
}

// Reader reads the packets of one direction: Next, then Pass, and again.
type Reader struct {
	link *Link
	dir  Direction
	src  *bufio.Reader

	begun      bool
	guarded    bool              // the last packet had a secret: with a wrong length the rest of it comes next
	secret     bool              // this packet has one
	spoiled    bool              // a sign-in packet was faulty: its length may be wrong, and the rest of it comes next
	aliases    map[uint16]string // 5.0: numbers instead of topics, own ones for each direction
	aliasBytes int

	// The packet that Next returned and Pass has not taken yet.
	packet *Packet
	raw    []byte // its first bytes as they came, secrets included: never leaves the Reader
	rest   int64  // how many of its bytes are still in src
	lost   bool   // not MQTT: everything up to the end belongs to it
	err    error  // src has ended with this
}

// Next waits for a packet and returns what it says. Its bytes are not passed
// on yet: Pass does that. Without a Pass they are dropped by the next Next.
//
// An error is the end of the connection. Anything unreadable is a packet with
// Err, so that its bytes are passed on too.
func (r *Reader) Next() (*Packet, error) {
	if r.packet != nil {
		_ = r.Pass(io.Discard)
	}
	if r.err != nil {
		return nil, r.err
	}
	first, err := r.src.ReadByte()
	if err != nil {
		r.err = err
		return nil, err
	}
	p := &Packet{Dir: r.dir, Type: Type(first >> 4)}
	r.packet, r.raw = p, []byte{first}
	if !r.possible(first) {
		return r.giveUp(), nil
	}
	r.begun = true

	length := 0
	for i := 0; ; i++ {
		b, err := r.src.ReadByte()
		if err != nil {
			r.err = err
			if r.guarded {
				return r.giveUp(), nil
			}
			p.Err, p.Size, p.Head = ErrCut, int64(len(r.raw)), slices.Clone(r.raw)
			return p, nil
		}
		r.raw = append(r.raw, b)
		length |= int(b&0x7f) << (7 * i)
		if b < 0x80 {
			break
		}
		if i == 3 {
			return r.giveUp(), nil
		}
	}
	header := len(r.raw)
	p.Size = int64(header + length)
	r.hold(min(length, MaxHeld-header))
	missing := p.Size - int64(len(r.raw))
	if r.err == nil {
		r.rest = missing
	}
	r.read(p, first, header, missing > 0)
	// MQTT has no such topics, but the rest of a password that swallows the
	// packets after it does.
	if r.guarded && (p.Err != nil || !utf8.ValidString(p.Topic) || strings.Contains(p.Topic, "\x00")) {
		return r.giveUp(), nil
	}
	r.guarded = r.secret
	return p, nil
}

// hold reads n more bytes into raw. Room is made as they come: the length is
// only a promise of the sender.
func (r *Reader) hold(n int) {
	for n > 0 && r.err == nil {
		at, step := len(r.raw), min(n, max(4096, len(r.raw)))
		r.raw = slices.Grow(r.raw, step)[:at+step]
		got, err := io.ReadFull(r.src, r.raw[at:])
		r.raw = r.raw[:at+got]
		n -= got
		if err == io.ErrUnexpectedEOF {
			err = io.EOF // that it was in the middle, the packet says
		}
		r.err = err
	}
}

// possible tells whether a packet can begin with this byte here.
func (r *Reader) possible(first byte) bool {
	t, flags := Type(first>>4), first&0x0f
	switch {
	case t == Unreadable, r.spoiled,
		!r.begun && r.dir == Up && t != Connect,
		!r.begun && r.dir == Down && t != Connack && t != Auth,
		r.guarded && !sentBy(r.dir, t):
		return false
	case t == Publish:
		return flags>>1&3 != 3
	case t == Pubrel, t == Subscribe, t == Unsubscribe:
		return flags&^8 == 2 // 3.1 marks a repeated one with the 8
	}
	return flags == 0
}

// sentBy tells whether this side sends packets of this type.
func sentBy(dir Direction, t Type) bool {
	switch t {
	case Connect, Subscribe, Unsubscribe, Pingreq:
		return dir == Up
	case Connack, Suback, Unsuback, Pingresp:
		return dir == Down
	}
	return true
}

// giveUp makes everything from here to the end one unreadable packet.
func (r *Reader) giveUp() *Packet {
	p := r.packet
	*p = Packet{Dir: r.dir, Type: Unreadable, Err: ErrNotMQTT, Size: int64(len(r.raw))}
	r.lost, r.rest = true, 0
	if r.spoiled || r.guarded {
		p.Hidden = []string{"unreadable rest"}
		return p
	}
	// Three bytes tell «GET» from a TLS hello, and are too few for a secret.
	p.Head = slices.Clone(r.raw)
	if more, _ := r.src.Peek(min(r.src.Buffered(), 2)); len(p.Head) < 3 {
		p.Head = append(p.Head, more...)
	}
	p.Head = p.Head[:min(len(p.Head), 3)]
	return p
}

// Pass writes the bytes of the packet to dst, exactly as they came. A long
// packet goes on while it is still coming in, and an unreadable one until the
// connection ends. The error is of dst; the end of the source is for Next.
//
// Pass still writes to the packet (ErrCut of a long one, the size of an
// unreadable one): another goroutine gets a copy.
func (r *Reader) Pass(dst io.Writer) error {
	raw := r.raw
	if r.packet == nil {
		return nil
	}
	r.raw = nil
	if _, err := dst.Write(raw); err != nil {
		return err
	}
	if err := r.stream(dst); err != nil {
		return err
	}
	r.packet = nil
	return nil
}

// stream passes on what was not held.
func (r *Reader) stream(dst io.Writer) error {
	if !r.lost && r.rest == 0 {
		return nil
	}
	buf := make([]byte, 32<<10)
	for r.err == nil && (r.lost || r.rest > 0) {
		part := buf
		if !r.lost {
			part = buf[:min(int64(len(buf)), r.rest)]
		}
		n, err := r.src.Read(part)
		r.err = err
		if r.lost {
			r.packet.Size += int64(n)
		} else {
			r.rest -= int64(n)
		}
		if n > 0 {
			if _, err := dst.Write(part[:n]); err != nil {
				return err
			}
		}
	}
	if r.rest > 0 {
		r.packet.Err, r.rest = ErrCut, 0
	}
	return nil
}
