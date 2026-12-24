package event

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// Until bounds a clear by time: only what came at that moment or before goes.
// Unix microseconds, the precision event timestamps are stored with; zero
// means "no bound".
type Until int64

// ParseUntil reads the until of a clear: unix seconds with a fraction, as in
// Event.Timestamp. Anything finer than a microsecond is cut down, never up,
// so rounding cannot take a newer event. A moment later than the server's
// clock is an error (milliseconds too): it would delete events that have yet
// to come, the ones the bound is there to keep.
func ParseUntil(raw string) (Until, error) {
	sec, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 {
		return 0, fmt.Errorf("until: %.40q is not a time in unix seconds", raw)
	}
	if sec > float64(time.Now().UnixMicro())/1_000_000 {
		return 0, fmt.Errorf("until: %.40q is later than the server's clock (unix seconds); take it from /api/events/cursor", raw)
	}
	u := Until(math.Round(sec * 1_000_000))
	if u.Seconds() > sec {
		u--
	}
	if u <= 0 {
		return 0, fmt.Errorf("until: %.40q is not a time in unix seconds", raw)
	}
	return u, nil
}

// Seconds is the bound in the unit of Event.Timestamp.
func (u Until) Seconds() float64 { return float64(u) / 1_000_000 }

// String is the bound as the store writes timestamps ("%.6f").
func (u Until) String() string { return fmt.Sprintf("%d.%06d", u/1_000_000, u%1_000_000) }
