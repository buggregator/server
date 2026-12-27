package inspector

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/buggregator/server/v2/internal/event"
)

// The SDK cuts the items of a long run into several requests
// (AbstractApiTransport::send). Only one of them has the transaction itself,
// the segments and errors of the others name it by hash. With the async
// transport they arrive in any order. All of them become one event.

// maxMergedBytes bounds one event: every part rewrites and re-broadcasts it.
const maxMergedBytes = 8 << 20

type item struct {
	Model       string          `json:"model"`
	Hash        string          `json:"hash"`
	Timestamp   *json.Number    `json:"timestamp"`
	Transaction json.RawMessage `json:"transaction"` // PHP sends an empty one as []
}

func (i item) isTransaction() bool { return i.Model == "transaction" }

// run is the hash of the transaction the item belongs to.
func (i item) run() string {
	if i.isTransaction() {
		return i.Hash
	}
	var hash string // SDK 2.x sends the hash itself
	if json.Unmarshal(i.Transaction, &hash) == nil {
		return hash
	}
	return event.ScalarString(event.Object(i.Transaction)["hash"])
}

// runHash returns the hash of the run every item belongs to; "" when an item
// names none or they are of several runs.
func runHash(payload json.RawMessage) string {
	var items []item
	if json.Unmarshal(payload, &items) != nil || len(items) == 0 {
		return ""
	}
	hash := items[0].run()
	for _, i := range items[1:] {
		if i.run() != hash {
			return ""
		}
	}
	return hash
}

// runUUID is the uuid of the event of a run. It depends on the project too:
// the same run sent to two projects is two events.
func runUUID(project, hash string) string {
	b := sha256.Sum256([]byte(project + "\x00" + hash))
	b[6] = (b[6] & 0x0f) | 0x80
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// mergePart adds a part of a run to the stored event: the transaction first
// (readers take it from there), the rest in the order of time. An item that is
// already stored is replaced, so a part sent twice changes nothing.
func mergePart(part json.RawMessage) func(json.RawMessage) (json.RawMessage, error) {
	return func(stored json.RawMessage) (json.RawMessage, error) {
		next, err := readEntries(part)
		if err != nil {
			return nil, err
		}
		// Without its transaction the event has no name and no time: that
		// part is taken always.
		if len(stored)+len(part) > maxMergedBytes && !slices.ContainsFunc(next, entry.isTransaction) {
			return nil, fmt.Errorf("%w: at most %d MB", event.ErrMergeLimit, maxMergedBytes>>20)
		}
		all, err := readEntries(stored)
		if err != nil {
			return nil, err
		}

		index := make(map[string]int, len(all)+len(next))
		for n, e := range all {
			index[e.key] = n
		}
		for _, e := range next {
			if n, ok := index[e.key]; ok {
				all[n] = e
				continue
			}
			index[e.key] = len(all)
			all = append(all, e)
		}

		sortEntries(all)
		raw := make([]json.RawMessage, len(all))
		for n, e := range all {
			raw[n] = e.raw
		}
		return json.Marshal(raw)
	}
}

type entry struct {
	item
	raw json.RawMessage
	key string // the same for the same item
	at  float64
}

func readEntries(payload json.RawMessage) ([]entry, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(payload, &raws); err != nil {
		return nil, err
	}
	entries := make([]entry, len(raws))
	for n, raw := range raws {
		// The form the store keeps, so equal items are equal bytes.
		raw, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		e := entry{raw: raw, at: -1}
		if err := json.Unmarshal(raw, &e.item); err != nil {
			return nil, err
		}
		if e.Timestamp != nil {
			if at, err := e.Timestamp.Float64(); err == nil {
				e.at = at
			}
		}
		// An error has no hash of its own.
		if e.key = e.Model + ":" + e.Hash; e.Hash == "" {
			e.key = string(raw)
		}
		entries[n] = e
	}
	return entries, nil
}

// sortEntries puts the transaction first and the rest by time; without a time
// on each of them they stay as they came.
func sortEntries(entries []entry) {
	timed := true
	for _, e := range entries {
		timed = timed && (e.isTransaction() || e.at >= 0)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.isTransaction() != b.isTransaction() {
			return a.isTransaction()
		}
		return timed && a.at < b.at
	})
}
