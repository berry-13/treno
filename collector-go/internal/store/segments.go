package store

import (
	"math"
	"sort"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// SegmentID is segments.ts segmentId.
func SegmentID(from, to string) string { return from + ">" + to }

func timeOfDaySec(epochMs float64) float64 {
	ymd := core.RomeYmd(int64(math.Floor(epochMs)))
	t, _ := time.Parse("2006-01-02", ymd)
	return core.JSRound((epochMs - float64(t.UnixMilli())) / 1000)
}

type segEvent struct {
	stopID               string
	schedArr, schedDep   core.NullF
	actualArr, actualDep core.NullF
	arrDelay, depDelay   core.NullF
}

// DeriveSegmentObservations is segments.ts deriveSegmentObservations.
func DeriveSegmentObservations(db *core.DB, runID float64, serviceDate, source string) int {
	rows := db.Query("SELECT stop_id, stop_sequence, sched_arr_epoch, sched_dep_epoch, actual_arr_epoch, actual_dep_epoch, arr_delay_sec, dep_delay_sec FROM train_stop_events WHERE run_id=? ORDER BY stop_sequence ASC, sched_arr_epoch ASC", runID)
	ev := make([]segEvent, len(rows))
	for i, r := range rows {
		ev[i] = segEvent{r.S("stop_id").V, r.F("sched_arr_epoch"), r.F("sched_dep_epoch"), r.F("actual_arr_epoch"), r.F("actual_dep_epoch"), r.F("arr_delay_sec"), r.F("dep_delay_sec")}
	}
	inserted := 0
	for i := 0; i+1 < len(ev); i++ {
		a, b := ev[i], ev[i+1]
		entered := core.Coalesce(a.actualDep, a.actualArr)
		left := core.Coalesce(b.actualArr, b.actualDep)
		if !entered.Valid || !left.Valid || left.V <= entered.V {
			continue
		}
		runtime := core.JSRound((left.V - entered.V) / 1000)
		aRef := core.Coalesce(a.schedDep, a.schedArr)
		bRef := core.Coalesce(b.schedArr, b.schedDep)
		if aRef.Valid && bRef.Valid {
			sched := core.JSRound((bRef.V - aRef.V) / 1000)
			if runtime < math.Max(30, sched*0.25) {
				continue
			}
		}
		entry := core.Coalesce(a.depDelay, a.arrDelay)
		exit := core.Coalesce(b.arrDelay, b.depDelay)
		var dd core.NullF
		if entry.Valid && exit.Valid {
			dd = core.F64(exit.V - entry.V)
		}
		weekday := float64(time.UnixMilli(int64(entered.V)).UTC().Weekday())
		r := db.Run("INSERT OR IGNORE INTO segment_observation(segment_id, run_id, service_date, from_stop_id, to_stop_id, entered_at, left_at, runtime_sec, entry_delay_sec, exit_delay_sec, delay_delta_sec, time_of_day_sec, weekday, source, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			SegmentID(a.stopID, b.stopID), runID, serviceDate, a.stopID, b.stopID, entered, left, runtime, entry, exit, dd,
			timeOfDaySec(entered.V), weekday, source, core.NowF())
		if r.Changes > 0 {
			inserted++
		}
	}
	return inserted
}

// Quantile is segments.ts quantile (sorted input, linear interpolation).
func Quantile(sorted []float64, q float64) core.NullF {
	if len(sorted) == 0 {
		return core.NullF{}
	}
	pos := float64(len(sorted)-1) * q
	lo, hi := int(math.Floor(pos)), int(math.Ceil(pos))
	if lo == hi {
		return core.F64(sorted[lo])
	}
	return core.F64(sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo)))
}

// BucketFor is segments.ts bucketFor.
func BucketFor(tod core.NullF) []string {
	if !tod.Valid {
		return []string{"all"}
	}
	h := tod.V / 3600
	if (h >= 7 && h < 9) || (h >= 16 && h < 19) {
		return []string{"all", "peak"}
	}
	return []string{"all", "off"}
}

// RefreshSegmentStats is segments.ts refreshSegmentStats (90-day lookback).
// The read is done in one pass with grouping in Go; the upserts run in one
// transaction like the TS.
func RefreshSegmentStats(db *core.DB) int {
	since := core.NowF() - 90*86400_000
	rows := db.Query("SELECT segment_id, runtime_sec, delay_delta_sec, time_of_day_sec FROM segment_observation WHERE entered_at >= ?", since)
	type grp struct {
		rt, dd []float64
		tod    core.NullF
	}
	order := []string{}
	groups := map[string]*grp{}
	for _, r := range rows {
		id := r.S("segment_id").V
		g := groups[id]
		if g == nil {
			g = &grp{}
			groups[id] = g
			order = append(order, id)
		}
		if v := r.F("runtime_sec"); v.Valid {
			g.rt = append(g.rt, v.V)
		}
		if v := r.F("delay_delta_sec"); v.Valid {
			g.dd = append(g.dd, v.V)
		}
		g.tod = r.F("time_of_day_sec")
	}
	db.Begin()
	err := core.Catch(func() {
		for _, id := range order {
			g := groups[id]
			rt := append([]float64(nil), g.rt...)
			dd := append([]float64(nil), g.dd...)
			sort.Float64s(rt)
			sort.Float64s(dd)
			for _, bucket := range BucketFor(g.tod) {
				if len(rt) < 5 {
					continue
				}
				db.Run("INSERT INTO segment_stats(segment_id, bucket, n, rt_p10, rt_p50, rt_p90, dd_p50, dd_p90, updated_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(segment_id, bucket) DO UPDATE SET n=excluded.n, rt_p10=excluded.rt_p10, rt_p50=excluded.rt_p50, rt_p90=excluded.rt_p90, dd_p50=excluded.dd_p50, dd_p90=excluded.dd_p90, updated_at=excluded.updated_at",
					id, bucket, float64(len(rt)), Quantile(rt, 0.10), Quantile(rt, 0.50), Quantile(rt, 0.90), Quantile(dd, 0.50), Quantile(dd, 0.90), core.NowF())
			}
		}
	})
	if err != nil {
		db.Rollback()
		panic(err)
	}
	db.Commit()
	return len(groups)
}

// SegmentStat is segments.ts SegmentStatRow.
type SegmentStat struct {
	Bucket              string
	N                   float64
	RtP10, RtP50, RtP90 core.NullF
	DdP50, DdP90        core.NullF
	Origin              string // live | prior
	ExcessP50Sec        core.NullF
}

const statCols = "segment_id, bucket, n, rt_p10, rt_p50, rt_p90, dd_p50, dd_p90"

func statFromRow(r *core.Row) *SegmentStat {
	return &SegmentStat{Bucket: r.S("bucket").V, N: r.N("n"), RtP10: r.F("rt_p10"), RtP50: r.F("rt_p50"), RtP90: r.F("rt_p90"), DdP50: r.F("dd_p50"), DdP90: r.F("dd_p90")}
}

func liveStatsRow(db *core.DB, seg, bucket string) *SegmentStat {
	if r := db.Get("SELECT "+statCols+" FROM segment_stats WHERE segment_id=? AND bucket=? AND n >= 5", seg, bucket); r != nil {
		return statFromRow(r)
	}
	return nil
}

func priorStatsRow(db *core.DB, seg, bucket string) *SegmentStat {
	if r := db.Get("SELECT "+statCols+", ex_p50 FROM segment_stats_prior WHERE segment_id=? AND bucket=? AND n >= 5 ORDER BY n DESC LIMIT 1", seg, bucket); r != nil {
		s := statFromRow(r)
		s.ExcessP50Sec = r.F("ex_p50")
		return s
	}
	return nil
}

const priorOnlySpreadFactor = 1.3

// StatsForSegment is segments.ts statsForSegment (live wins, prior widened).
func StatsForSegment(db *core.DB, seg string, tod core.NullF) *SegmentStat {
	preferred := "off"
	for _, b := range BucketFor(tod) {
		if b != "all" {
			preferred = b
			break
		}
	}
	live := liveStatsRow(db, seg, preferred)
	if live == nil {
		live = liveStatsRow(db, seg, "all")
	}
	if live != nil {
		live.Origin = "live"
		return live
	}
	prior := priorStatsRow(db, seg, preferred)
	if prior == nil {
		prior = priorStatsRow(db, seg, "all")
	}
	if prior == nil {
		return nil
	}
	widen := func(p50, edge core.NullF, up bool) core.NullF {
		if !p50.Valid || !edge.Valid {
			return core.Coalesce(edge, p50)
		}
		sign := -1.0
		if up {
			sign = 1
		}
		return core.F64(p50.V + sign*priorOnlySpreadFactor*math.Abs(edge.V-p50.V))
	}
	return &SegmentStat{
		Bucket: prior.Bucket, N: prior.N, Origin: "prior", ExcessP50Sec: prior.ExcessP50Sec,
		RtP10: widen(prior.RtP50, prior.RtP10, false), RtP50: prior.RtP50, RtP90: widen(prior.RtP50, prior.RtP90, true),
		DdP50: prior.DdP50, DdP90: widen(prior.DdP50, prior.DdP90, true),
	}
}

// CorridorDelta is segments.ts corridorDelta (last 3 traversals within 3 h).
func CorridorDelta(db *core.DB, seg string) core.NullF {
	since := core.NowF() - 3*3600_000
	rows := db.Query("SELECT delay_delta_sec FROM segment_observation WHERE segment_id=? AND entered_at >= ? AND delay_delta_sec IS NOT NULL ORDER BY entered_at DESC LIMIT ?", seg, since, 3.0)
	var vals []float64
	for _, r := range rows {
		if v := r.F("delay_delta_sec"); v.Valid {
			vals = append(vals, v.V)
		}
	}
	if len(vals) == 0 {
		return core.NullF{}
	}
	sort.Float64s(vals)
	return core.F64(vals[len(vals)/2])
}

// LogSegmentSummary is segments.ts logSegmentSummary.
func LogSegmentSummary(db *core.DB) {
	r := db.Get("SELECT (SELECT COUNT(*) FROM segment_observation) AS obs, (SELECT COUNT(*) FROM segment_stats) AS segs, (SELECT COUNT(DISTINCT segment_id) FROM segment_stats_prior) AS priorSegs")
	var o, s, p float64
	if r != nil {
		o, s, p = r.N("obs"), r.N("segs"), r.N("priorSegs")
	}
	core.Info("segments: stats", core.F("observations", o), core.F("segmentsWithStats", s), core.F("segmentsWithPriors", p))
}

// ---------------------------------------------------------------- quality (§45)

// IngestRowFlags is quality.ts ingestRowFlags.
func IngestRowFlags(db *core.DB, runID, ts float64, source string, observedAt, delay core.NullF) []string {
	prev := db.Get("SELECT observed_at, delay_seconds FROM train_observations WHERE run_id=? AND source=? ORDER BY ts DESC, id DESC LIMIT 1", runID, source)
	var pObs, pDelay core.NullF
	if prev != nil {
		pObs, pDelay = prev.F("observed_at"), prev.F("delay_seconds")
	}
	flags := []string{}
	if pObs.Valid && observedAt.Valid && pObs.V-observedAt.V >= 1000 {
		flags = append(flags, "OUT_OF_ORDER")
	}
	if observedAt.Valid && ts-observedAt.V > 10*60_000 {
		flags = append(flags, "STALE_SOURCE")
	}
	if pDelay.Valid && delay.Valid && math.Abs(delay.V-pDelay.V) > 3600 {
		flags = append(flags, "DELAY_JUMP")
	}
	return flags
}

// ---------------------------------------------------------------- conflicts (§78)

// RecordSourceConflict is conflicts-backfill.ts recordSourceConflict.
func RecordSourceConflict(db *core.DB, runID float64, source string, ts float64, observedAt core.NullF, delaySec float64) bool {
	var other string
	switch source {
	case "mia":
		other = "viaggiatreno"
	case "viaggiatreno":
		other = "mia"
	default:
		return false
	}
	o := db.Get("SELECT delay_seconds FROM train_observations WHERE run_id=? AND source=? AND delay_seconds IS NOT NULL AND ts>=? AND ts<=? ORDER BY ts DESC LIMIT 1", runID, other, ts-90_000, ts)
	if o == nil {
		return false
	}
	valueY := o.N("delay_seconds")
	spread := math.Abs(delaySec - valueY)
	if spread <= 120 {
		return false
	}
	dup := db.Get("SELECT COUNT(*) AS n FROM source_conflicts WHERE run_id=? AND field=? AND ts>? AND ts<=?", runID, "delay_seconds", ts-5*60_000, ts)
	if dup != nil && dup.N("n") > 0 {
		return false
	}
	sa, va, sb, vb := source, delaySec, other, valueY
	if !(source < other) {
		sa, va, sb, vb = other, valueY, source, delaySec
	}
	db.Run("INSERT INTO source_conflicts(run_id, ts, field, value_a, value_b, source_a, source_b, spread_seconds, observed_at) VALUES(?,?,?,?,?,?,?,?,?)",
		runID, ts, "delay_seconds", va, vb, sa, sb, core.JSRound(spread), observedAt)
	return true
}
