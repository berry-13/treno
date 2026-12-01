package core

import (
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

// Clock indirection: every Date.now() of the Node collector maps to Now().
// Production uses the wall clock. Two test hooks exist:
//   - SetFixedNow / AdvanceTo: the deterministic replay harness drives time.
//   - TRENO_REPLAY_CLOCK_START (epoch ms): the side-by-side replay shifts the
//     whole process clock so it "lives" on an archived service day; the Node
//     side gets the identical shift from equiv/node-clock-shift.mjs.
var (
	fixed     atomic.Int64 // 0 = not fixed
	offsetMs  int64
	startedAt = time.Now()
)

func init() {
	if v := os.Getenv("TRENO_REPLAY_CLOCK_START"); v != "" {
		if start, err := strconv.ParseInt(v, 10, 64); err == nil && start > 0 {
			offsetMs = start - startedAt.UnixMilli()
		}
	}
}

// Now is Date.now(): epoch milliseconds.
func Now() int64 {
	if f := fixed.Load(); f != 0 {
		return f
	}
	return time.Now().UnixMilli() + offsetMs
}

// NowF is Date.now() as a JS number.
func NowF() float64 { return float64(Now()) }

// SetFixedNow pins the clock (0 releases it). Test/replay only.
func SetFixedNow(ms int64) { fixed.Store(ms) }
