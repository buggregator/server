package mqtt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/buggregator/server/v2/internal/retention"
	"github.com/buggregator/server/v2/internal/storage"
)

// What is over a cap goes with the writer's batches, what is too old when
// retention asks. Each transaction deletes one slice at most, since all other
// writers of the database wait for it. The writer's slices are smaller where
// deleting takes long: rows spread over a file of some GB took ten times as
// long as those in memory.
const (
	purgeRows  = 5000
	purgeBytes = 64 << 20
	purgeTime  = 50 * time.Millisecond // that a slice should take at most
	paceStart  = 1. / 8                // of purgeRows and purgeBytes
	paceMin    = 1. / 64
	// Retention deletes beside the writer, which then waits.
	pruneRows  = 500
	pruneBytes = 16 << 20
	// dropOwners is how many topics, and how many clients, a batch drops.
	dropOwners = 1000
	// What a batch has added over the cap is deleted before the next one is
	// written, in more slices with a pause for the other writers.
	repayFrom  = 1 << 20
	repayPause = 5 * time.Millisecond
)

// About what a row takes besides its texts and its content, indexes included.
// Migration 000070 has the same.
const (
	messageCost = 200
	packetCost  = 200
)

// kind is a table whose rows go in slices.
type kind uint8

const (
	kindMessages kind = iota // of a topic
	kindPackets              // of a client
	kindLinks                // of a client, with their subscriptions
)

// tables: owner is the column of the topic or client, n orders its rows, at is
// their time. weight is what a row takes in bytes, for a link the number of its
// subscriptions.
var tables = [...]struct{ name, owner, n, at, weight string }{
	kindMessages: {"mqtt_messages", "topic_id", "n", "at", fmt.Sprintf(`MIN(size, %d) + OCTET_LENGTH(start) + OCTET_LENGTH(props) + %d`, maxStored, messageCost)},
	kindPackets:  {"mqtt_packets", "client_id", "n", "at", fmt.Sprintf(`COALESCE(OCTET_LENGTH(head), 0) + OCTET_LENGTH(info) + %d`, packetCost)},
	kindLinks:    {"mqtt_links", "client_id", "id", "ended_at", `(SELECT COUNT(*) FROM mqtt_subs WHERE link_id = mqtt_links.id)`},
}

func (m *message) weight() int64 {
	return min(m.size, maxStored) + int64(len(m.start)+len(m.props)) + messageCost
}

func (p *packet) weight() int64 { return int64(len(p.head)+len(p.info)) + packetCost }

// slice is what one transaction deletes.
type slice struct {
	rows, maxRows   int
	bytes, maxBytes int64 // of messages and packets
}

func (s *slice) full() bool { return s.rows >= s.maxRows || s.bytes >= s.maxBytes }

// nextSlice may delete what the last ones had the time for, and no fewer rows and
// bytes than the batch has added. Far over the cap (it was
// lowered) there is nothing to hold, and the other writers go first.
func (r *recorder) nextSlice(added int64) *slice {
	rows := len(r.messages) + len(r.packets) + len(r.dirtyTopics) + len(r.dirtyClients)
	if r.farOver {
		rows, added = 0, 0
	}
	return &slice{maxRows: min(max(int(purgeRows*r.pace), rows), purgeRows), maxBytes: min(max(int64(purgeBytes*r.pace), added), purgeBytes)}
}

// paced sets the size of the next slice by the time this one took.
func (r *recorder) paced(s *slice, took time.Duration) {
	switch {
	case took > purgeTime:
		r.pace = max(r.pace/2, paceMin)
	case s.full() && took < purgeTime/2:
		r.pace = min(r.pace*2, 1)
	}
}

func (s *slice) add(k kind, weight int64) {
	s.rows++
	if k == kindLinks {
		s.rows += int(weight)
	} else {
		s.bytes += weight
	}
}

func (r *recorder) setOver(total int64) {
	r.over = r.caps.bytes > 0 && total > r.caps.bytes
	r.farOver = r.over && total > r.caps.bytes+r.caps.bytes/4
}

// shrink writes the new total and deletes the oldest messages and packets while
// it is over the cap.
func (r *recorder) shrink(s *statements, gone *slice, added int64) {
	total := added - gone.bytes
	s.each(`SELECT bytes, 0 FROM mqtt_total`, func(bytes, _ int64) bool {
		total += bytes
		return true
	})
	over := func() bool { return r.caps.bytes > 0 && total > r.caps.bytes }
	if over() && !gone.full() {
		var last [2]struct{ at, id int64 } // that go, of each kind
		rows := 0
		s.oldest(func(k kind, id, at, weight int64) bool {
			if !over() || gone.full() {
				return false
			}
			last[k].at, last[k].id = at, id
			rows++
			gone.add(k, weight)
			total -= weight
			return true
		})
		for k, l := range last {
			if l.id != 0 {
				s.exec(`DELETE FROM `+tables[k].name+` WHERE (at, id) <= (?, ?)`, l.at, l.id)
				if kind(k) == kindMessages {
					r.goneTo = max(r.goneTo, l.at)
				}
			}
		}
		if rows == 0 && s.err == nil {
			total = 0 // there is nothing
		}
	}
	r.setOver(total)
	// A quarter more than what came, so that it gets smaller under any load.
	if r.debt = max(r.debt+added+added/4-gone.bytes, 0); !r.over {
		r.debt = 0
	}
	s.exec(`UPDATE mqtt_total SET bytes = ?, last_client = ?, last_link = ?, last_topic = ?, last_message = ?, last_packet = ?`,
		max(total, 0), r.lastClient, r.lastLink, r.lastTopic, r.lastMessage, r.lastPacket)
}

var oldestRows = `SELECT 0 AS kind, id, at, ` + tables[kindMessages].weight + ` FROM mqtt_messages
	UNION ALL SELECT 1, id, at, ` + tables[kindPackets].weight + ` FROM mqtt_packets ORDER BY at, id`

// oldest reads messages and packets, the oldest first, until f returns false.
// Both come from an index on at, so no more is read than f takes.
func (s *statements) oldest(f func(k kind, id, at, weight int64) bool) {
	if s.err != nil {
		return
	}
	rows, err := s.tx.QueryContext(s.ctx, oldestRows)
	if err != nil {
		s.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		var k kind
		var id, at, weight int64
		if s.err = rows.Scan(&k, &id, &at, &weight); s.err != nil || !f(k, id, at, weight) {
			return
		}
	}
	s.err = rows.Err()
}

// aging tells the writer that the rows before a time are deleted: topics and
// clients without any go too.
type aging struct {
	before time.Time
	begins bool // the rows are about to be deleted
	rows   int
}

// PruneBefore implements module.AgePruner: messages, packets and ended links by
// age, then the topics and clients that have been silent since.
func (m *Module) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
	if m.queue == nil {
		return 0, nil
	}
	// From now on no delivery is tied to a message that goes.
	if m.queue.Put(frame{at: time.Now(), aging: &aging{before: cutoff, begins: true}}, 0, true) {
		m.queue.Flush()
	}
	total := 0
	for k := range tables {
		err := storage.InBatches(ctx, func(size int) (bool, error) {
			n, more, err := m.pruneSlice(ctx, kind(k), cutoff, min(size, pruneRows))
			total += n
			return more, err
		})
		if err != nil {
			return total, err
		}
	}
	if m.queue.Put(frame{at: time.Now(), aging: &aging{before: cutoff, rows: total}}, 0, true) {
		m.queue.Flush()
	}
	return total, nil
}

// pruneSlice deletes up to most rows of a table that are older than cutoff.
func (m *Module) pruneSlice(ctx context.Context, k kind, cutoff time.Time, most int) (n int, more bool, err error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	t := tables[k]
	rows, err := tx.QueryContext(ctx, `SELECT id, `+t.weight+` FROM `+t.name+` WHERE `+t.at+` < ? ORDER BY `+t.at+`, id LIMIT ?`, cutoff.UnixMilli(), most)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	gone := slice{maxRows: most, maxBytes: pruneBytes}
	var ids []int64
	for !gone.full() && rows.Next() {
		var id, weight int64
		if err := rows.Scan(&id, &weight); err != nil {
			return 0, false, err
		}
		ids = append(ids, id)
		gone.add(k, weight)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
		return 0, false, err
	}
	list, _ := json.Marshal(ids)
	in := ` IN (SELECT value FROM json_each(?))`
	if k == kindLinks {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mqtt_subs WHERE link_id`+in, string(list)); err != nil {
			return 0, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+t.name+` WHERE id`+in, string(list)); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mqtt_total SET bytes = MAX(bytes - ?, 0)`, gone.bytes); err != nil {
		return 0, false, err
	}
	return len(ids), gone.full(), tx.Commit()
}

// OldestShare implements module.AgePruner.
func (m *Module) OldestShare(ctx context.Context, share float64) (oldest time.Time, err error) {
	if m.db == nil {
		return time.Time{}, nil
	}
	for _, t := range tables[:kindLinks] {
		at, err := retention.OldestShare(ctx, m.db, t.name, t.at, `1 = 1`, share)
		if err != nil {
			return time.Time{}, err
		}
		if oldest.IsZero() || !at.IsZero() && at.Before(oldest) {
			oldest = at
		}
	}
	return oldest, nil
}

// storedBytes is what messages and packets take.
func storedBytes(ctx context.Context, db *sql.DB) (n int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT bytes FROM mqtt_total`).Scan(&n)
	return n, err
}
