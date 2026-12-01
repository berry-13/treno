package core

import (
	"fmt"
	"math"
	"strings"
	"time"
	_ "time/tzdata" // static binary: Europe/Rome without /usr/share/zoneinfo
)

// Rome is Europe/Rome (GOAL.md §80): UTC instants internally, Rome wall
// clock for service-day logic. Ported 1:1 from packages/core/src/time.ts.
var Rome = mustLoc("Europe/Rome")

func mustLoc(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

func msTime(ms int64) time.Time { return time.UnixMilli(ms) }

// RomeYmd is the Rome calendar date of an instant (YYYY-MM-DD).
func RomeYmd(epochMs int64) string { return msTime(epochMs).In(Rome).Format("2006-01-02") }

// RomeHour is the Rome wall-clock hour (0..23).
func RomeHour(epochMs int64) int { return msTime(epochMs).In(Rome).Hour() }

// RomeHourOr12 mirrors Number(toLocaleString(..., {hour:'numeric', hour12:false})) || 12:
// midnight ("00") is falsy in JS and collapses to 12.
func RomeHourOr12(epochMs float64) int {
	h := RomeHour(int64(math.Trunc(epochMs)))
	if h == 0 {
		return 12
	}
	return h
}

// dateUTC is Date.UTC(y, m-1, d, h, mi, s).
func dateUTC(y, m, d, h, mi, s int) int64 {
	return time.Date(y, time.Month(m), d, h, mi, s, 0, time.UTC).UnixMilli()
}

// romeOffsetMs reproduces time.ts romeOffsetMs, including its truncation of
// the instant to whole seconds.
func romeOffsetMs(epochMs int64) int64 {
	t := msTime(epochMs).In(Rome)
	asUtc := dateUTC(t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second())
	return asUtc - epochMs
}

func parseYmd(ymd string) (int, int, int) {
	n := func(s string) int { return int(StringToNumber(s)) }
	if len(ymd) < 10 {
		return 0, 0, 0
	}
	return n(ymd[0:4]), n(ymd[5:7]), n(ymd[8:10])
}

// RomeWallToEpoch converts Rome wall clock (date + seconds since that
// midnight, possibly > 86400) to epoch ms, with the same two-pass offset
// correction as the TypeScript.
func RomeWallToEpoch(ymd string, secSinceMidnight float64) float64 {
	dayOffset := math.Floor(secSinceMidnight / 86400)
	secInDay := secSinceMidnight - dayOffset*86400
	h := math.Floor(secInDay / 3600)
	mi := math.Floor((secInDay - h*3600) / 60)
	s := secInDay - h*3600 - mi*60
	y, m, d := parseYmd(ymd)
	base := float64(dateUTC(y, m, d, 0, 0, 0)) + dayOffset*86400_000
	guess := base + (h*3600+mi*60+s)*1000
	epoch := guess
	for i := 0; i < 2; i++ {
		epoch = guess - float64(romeOffsetMs(int64(math.Floor(epoch))))
	}
	return epoch
}

// HmsToSeconds is time.ts hmsToSeconds ("HH:MM" or "HH:MM:SS", hours may exceed 23).
func HmsToSeconds(hms NullS) NullF {
	if !hms.Valid {
		return NullF{}
	}
	l := UTF16Len(hms.V)
	if l < 4 || l > 8 {
		return NullF{}
	}
	c := strings.TrimFunc(hms.V, isJSWhitespace)
	var h, mi, s float64
	switch UTF16Len(c) {
	case 5:
		h, mi = StringToNumber(sub16(c, 0, 2)), StringToNumber(sub16(c, 3, 5))
	case 8:
		h, mi, s = StringToNumber(sub16(c, 0, 2)), StringToNumber(sub16(c, 3, 5)), StringToNumber(sub16(c, 6, 8))
	default:
		return NullF{}
	}
	if !finite(h) || !finite(mi) || !finite(s) {
		return NullF{}
	}
	return F64(h*3600 + mi*60 + s)
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// Finite is Number.isFinite.
func Finite(f float64) bool { return finite(f) }

// sub16 is String.prototype.slice on UTF-16 indices (ASCII fast path).
func sub16(s string, a, b int) string {
	r := []rune(s)
	var u []uint16
	for _, c := range r {
		if c >= 0x10000 {
			c -= 0x10000
			u = append(u, uint16(0xd800+(c>>10)), uint16(0xdc00+(c&0x3ff)))
		} else {
			u = append(u, uint16(c))
		}
	}
	if b > len(u) {
		b = len(u)
	}
	if a > b {
		return ""
	}
	var out []rune
	for i := a; i < b; i++ {
		c := u[i]
		if c >= 0xd800 && c < 0xdc00 && i+1 < b && u[i+1] >= 0xdc00 && u[i+1] < 0xe000 {
			out = append(out, rune(0x10000+(int(c)-0xd800)<<10+(int(u[i+1])-0xdc00)))
			i++
			continue
		}
		if c >= 0xd800 && c < 0xe000 {
			out = append(out, 0xfffd)
			continue
		}
		out = append(out, rune(c))
	}
	return string(out)
}

// Slice16 is s.slice(a, b) on UTF-16 code units.
func Slice16(s string, a, b int) string { return sub16(s, a, b) }

// SecondsToHms is time.ts secondsToHms.
func SecondsToHms(sec float64) string {
	sign := ""
	if sec < 0 {
		sign = "-"
	}
	a := int64(JSRound(math.Abs(sec)))
	h, mi, s := a/3600, (a%3600)/60, a%60
	return fmt.Sprintf("%s%02d:%02d:%02d", sign, h, mi, s)
}

// YmdPlusDays shifts a YYYY-MM-DD by n days.
func YmdPlusDays(ymd string, n int) string {
	y, m, d := parseYmd(ymd)
	return time.Date(y, time.Month(m), d+n, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// ISO is new Date(ms).toISOString() (ms truncated toward zero like TimeClip).
func ISO(ms float64) string {
	return time.UnixMilli(int64(math.Trunc(ms))).UTC().Format("2006-01-02T15:04:05.000Z")
}

// DateParse is Date.parse for the ISO-8601 shapes the providers emit:
// YYYY-MM-DD (UTC), YYYY-MM-DDTHH:mm[:ss[.sss]] with Z / ±HH:mm, or without
// an offset (host-local time, like JS). Returns NaN when unparseable.
func DateParse(s string) float64 {
	layouts := []struct {
		layout string
		local  bool
	}{
		{"2006-01-02T15:04:05.999999999Z07:00", false},
		{"2006-01-02T15:04Z07:00", false},
		{"2006-01-02T15:04:05.999999999", true},
		{"2006-01-02T15:04", true},
		{"2006-01-02", false},
		{"2006-01", false},
		{"2006", false},
	}
	for _, l := range layouts {
		var t time.Time
		var err error
		if l.local {
			t, err = time.ParseInLocation(l.layout, s, time.Local)
		} else {
			t, err = time.Parse(l.layout, s)
		}
		if err == nil {
			return float64(t.UnixMilli())
		}
	}
	// JS also accepts a space instead of 'T' and other legacy forms; the
	// providers in scope never send them.
	return math.NaN()
}
