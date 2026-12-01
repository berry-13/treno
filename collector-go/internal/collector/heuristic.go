package collector

import (
	"math"
	"os"
	"sort"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/store"
)

const heuristicModelVersion = "heuristic-v1"

// stopEventLite is heuristic.ts StopEventLite.
type stopEventLite struct {
	stopID               string
	schedArr, schedDep   core.NullF
	actualArr, actualDep core.NullF
}

// features is heuristic.ts HeuristicPrediction.features, serialized in the
// TS object-literal order (features_json is read by the trainer).
type features struct {
	anchorKind                                      core.NullS
	anchorStopID                                    core.NullS
	anchorEpoch                                     float64
	remainingSegments, statsCoverage                float64
	corridorAdjustSec, operatorWeight               float64
	independentP50                                  float64
	originDepDelaySec, trainHistoryDelaySec         core.NullF
	networkDelaySec, operatorEtaDriftSec            core.NullF
	alertsRun24h, alertsRoute24h                    float64
	precipMm                                        core.NullF
	precipSource                                    core.NullS
	strikeActive, eventHoursToStart                 core.NullF
	holiday                                         float64
	upstreamStopMaxDelaySec, upstreamStopDelayedCnt core.NullF
	routeID                                         core.NullS
	etaAccelSec, delaySourceSpreadSec               core.NullF
	corrEvidence, corrSevere, corrCancelled         float64
	corrMedianDelta                                 core.NullF
	corrPersisted                                   core.NullF
	// residual extras
	hasBase                                  bool
	baseP10, baseP50, baseP90, correctionSec float64
}

func (f *features) obj() core.Obj {
	o := core.Obj{
		{K: "anchorKind", V: f.anchorKind}, {K: "anchorStopId", V: f.anchorStopID}, {K: "anchorEpoch", V: f.anchorEpoch},
		{K: "remainingSegments", V: f.remainingSegments}, {K: "statsCoverage", V: f.statsCoverage},
		{K: "corridorAdjustSec", V: f.corridorAdjustSec}, {K: "operatorWeight", V: f.operatorWeight},
		{K: "independentP50", V: f.independentP50}, {K: "originDepDelaySec", V: f.originDepDelaySec},
		{K: "trainHistoryDelaySec", V: f.trainHistoryDelaySec}, {K: "networkDelaySec", V: f.networkDelaySec},
		{K: "operatorEtaDriftSec", V: f.operatorEtaDriftSec}, {K: "alertsRun24h", V: f.alertsRun24h},
		{K: "alertsRoute24h", V: f.alertsRoute24h}, {K: "precipMm", V: f.precipMm}, {K: "precipSource", V: f.precipSource},
		{K: "strikeActive", V: f.strikeActive}, {K: "eventHoursToStart", V: f.eventHoursToStart}, {K: "holiday", V: f.holiday},
		{K: "upstreamStopMaxDelaySec", V: f.upstreamStopMaxDelaySec}, {K: "upstreamStopDelayedCount", V: f.upstreamStopDelayedCnt},
		{K: "routeId", V: f.routeID}, {K: "etaAccelSec", V: f.etaAccelSec}, {K: "delaySourceSpreadSec", V: f.delaySourceSpreadSec},
		{K: "corridorEvidenceTrains", V: f.corrEvidence}, {K: "corridorSevereTrains", V: f.corrSevere},
		{K: "corridorCancelledTrains", V: f.corrCancelled}, {K: "corridorMedianDeltaSec", V: f.corrMedianDelta},
		{K: "corridorEvidencePersisted", V: f.corrPersisted},
	}
	if f.hasBase {
		o = append(o, core.KV{K: "baseP10", V: f.baseP10}, core.KV{K: "baseP50", V: f.baseP50}, core.KV{K: "baseP90", V: f.baseP90}, core.KV{K: "correctionSec", V: f.correctionSec})
	}
	return o
}

type prediction struct {
	p10, p50, p90 float64
	confidence    float64
	modelVersion  string
	f             features
}

// predictHeuristic is heuristic.ts predictHeuristic.
func (c *Collector) predictHeuristic(run *store.RunRecord, st *fusedState, events []stopEventLite) *prediction {
	db := c.db
	if len(events) < 2 {
		return nil
	}
	destArr := core.Coalesce(events[len(events)-1].schedArr, run.SchedArrEpoch)
	if !destArr.Valid {
		return nil
	}
	if st.status == "arrived" || st.status == "cancelled" {
		return nil
	}
	anchorIdx := -1
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].actualDep.Valid || events[i].actualArr.Valid {
			anchorIdx = i
			break
		}
	}
	var anchor core.NullF
	var anchorKind core.NullS
	dwell := 0.0
	if anchorIdx >= 0 {
		a := events[anchorIdx]
		if a.actualDep.Valid {
			anchor, anchorKind = a.actualDep, core.S("actual_dep")
		} else {
			anchor, anchorKind, dwell = a.actualArr, core.S("actual_arr"), 45
		}
	} else {
		anchor, anchorKind = run.SchedDepEpoch, core.S("schedule")
		if anchor.Valid && st.operatorDelaySec.Valid && core.NowF() > anchor.V {
			anchor = core.F64(anchor.V + st.operatorDelaySec.V*1000)
		}
	}
	if !anchor.Valid {
		return nil
	}
	from := 0
	if anchorIdx >= 0 {
		from = anchorIdx
	}
	type seg struct {
		from, to stopEventLite
		sched    core.NullF
	}
	var segs []seg
	for i := from; i+1 < len(events); i++ {
		f, t := events[i], events[i+1]
		fRef, tRef := core.Coalesce(f.schedDep, f.schedArr), core.Coalesce(t.schedArr, t.schedDep)
		var s core.NullF
		if fRef.Valid && tRef.Valid {
			s = core.F64(core.JSRound((tRef.V - fRef.V) / 1000))
		}
		segs = append(segs, seg{f, t, s})
	}
	if len(segs) == 0 {
		return nil
	}
	total := dwell
	corrAdj := 0.0
	spreadSq := 0.0
	withStats := 0
	for _, sg := range segs {
		segID := store.SegmentID(sg.from.stopID, sg.to.stopID)
		tod := core.JSRound(math.Mod(math.Mod(anchor.V, 86400_000)+8640_000, 86400_000) / 1000)
		stats := store.StatsForSegment(db, segID, core.F64(tod))
		var base core.NullF
		if stats != nil && stats.Origin == "prior" && sg.sched.Valid {
			base = sg.sched
		} else if stats != nil {
			base = core.Coalesce(stats.RtP50, sg.sched)
		} else {
			base = sg.sched
		}
		if stats != nil && stats.Origin != "prior" {
			withStats++
		}
		if !base.Valid {
			continue
		}
		corridor := store.CorridorDelta(db, segID).Or(0)
		corrAdj += corridor
		total += math.Max(30, base.V+corridor)
		guess := math.Max(45, 0.25*sg.sched.Or(180))
		var prior core.NullF
		if stats != nil && stats.Origin == "prior" && stats.RtP90.Valid && stats.RtP10.Valid {
			prior = core.F64(math.Max(20, (stats.RtP90.V-stats.RtP10.V)/2))
		}
		var spread float64
		switch {
		case stats != nil && stats.Origin == "live":
			spread = math.Max(20, (stats.RtP90.Or(0)-stats.RtP10.Or(0))/2) // null coerces to 0 in JS arithmetic
		case prior.Valid:
			spread = math.Max(guess, prior.V)
		default:
			spread = guess
		}
		spreadSq += spread * spread
	}
	independentP50 := anchor.V + total*1000
	coverage := 0.0
	if len(segs) > 0 {
		coverage = float64(withStats) / float64(len(segs))
	}
	opEta := st.destinationOperatorEta
	wOp := 0.65
	if !opEta.Valid {
		wOp = 0
	} else {
		freshest := math.Inf(1)
		for _, s := range st.sources {
			freshest = math.Min(freshest, s.ageSec.Or(math.Inf(1)))
		}
		if core.Finite(freshest) && freshest > 300 {
			wOp = 0.45
		}
		if coverage < 0.34 {
			wOp = math.Max(wOp, 0.8)
		}
		if coverage >= 0.67 {
			wOp = math.Min(wOp, 0.55)
		}
	}
	var p50 float64
	if opEta.Valid {
		p50 = core.JSRound(wOp*opEta.V + (1-wOp)*independentP50)
	} else {
		p50 = core.JSRound(independentP50)
	}
	spreadTotal := math.Min(15*60, math.Sqrt(spreadSq)+40)
	p10 := core.JSRound(p50 - 0.8*spreadTotal*1000)
	p90 := core.JSRound(p50 + 1.2*spreadTotal*1000)
	confBase := 0.35
	switch st.confidence {
	case "HIGH":
		confBase = 0.75
	case "MEDIUM":
		confBase = 0.55
	}
	penalty := 0.0
	if st.provDelay != nil && st.provDelay.disagreement.Valid && st.provDelay.disagreement.V > 300 {
		penalty = 0.1
	}
	opPen := 0.0
	if !opEta.Valid {
		opPen = -0.1
	}
	conf := core.JSRound((confBase*(0.6+0.4*math.Min(1, coverage))+opPen-penalty)*100) / 100

	// features (IIFE in the TS; same evaluation order)
	ctxOrigin, ctxHist := contextFeatures(db, run)
	alRun, alRoute := alertFeatures(db, run)
	stopIDs := make([]string, len(events))
	for i, e := range events {
		stopIDs[i] = e.stopID
	}
	strike, evHours, holiday := eventFeatures(db, run.ServiceDate, stopIDs)
	nextIdx := 0
	if anchorIdx >= 0 {
		nextIdx = anchorIdx + 1
	}
	var nextStop core.NullS
	if nextIdx < len(events) {
		nextStop = core.S(events[nextIdx].stopID)
	}
	upMax, upCnt := upstreamFeatures(db, nextStop)
	drift, accel := operatorEtaVelocity(db, run.ID)
	ev, persisted := c.liveCorridorEvidence(run.ID, events)
	var anchorStop core.NullS
	if anchorIdx >= 0 {
		anchorStop = core.S(events[anchorIdx].stopID)
	}
	gauge := c.gaugePrecipMm()
	precip := gauge
	if !precip.Valid {
		precip = c.currentPrecipMm()
	}
	psrc := c.precipSource()
	if c.gaugePrecipMm().Valid {
		psrc = core.S("arpa-gauge")
	}
	f := features{
		anchorKind: anchorKind, anchorStopID: anchorStop, anchorEpoch: anchor.V,
		remainingSegments: float64(len(segs)), statsCoverage: core.JSRound(coverage*100) / 100,
		corridorAdjustSec: core.JSRound(corrAdj), operatorWeight: wOp, independentP50: independentP50,
		originDepDelaySec: ctxOrigin, trainHistoryDelaySec: ctxHist,
		networkDelaySec: c.networkDelayNow(), operatorEtaDriftSec: drift,
		alertsRun24h: alRun, alertsRoute24h: alRoute, precipMm: precip, precipSource: psrc,
		strikeActive: strike, eventHoursToStart: evHours, holiday: holiday,
		upstreamStopMaxDelaySec: upMax, upstreamStopDelayedCnt: upCnt,
		routeID: run.RouteID, etaAccelSec: accel,
		delaySourceSpreadSec: latestConflictSpread(db, run.ID, core.NowF()),
		corrEvidence:         ev.trains, corrSevere: ev.severe, corrCancelled: ev.cancelled,
		corrMedianDelta: ev.median, corrPersisted: persisted,
	}
	return &prediction{p10: p10, p50: p50, p90: p90, confidence: math.Max(0.05, math.Min(0.95, conf)), modelVersion: heuristicModelVersion, f: f}
}

func latestConflictSpread(db *core.DB, runID, at float64) core.NullF {
	r := db.Get("SELECT spread_seconds FROM source_conflicts WHERE run_id=? AND field='delay_seconds' AND ts<=? ORDER BY ts DESC LIMIT 1", runID, at)
	if r == nil {
		return core.NullF{}
	}
	return r.F("spread_seconds")
}

func contextFeatures(db *core.DB, run *store.RunRecord) (origin, hist core.NullF) {
	o := db.Get("SELECT (e.actual_dep_epoch - e.sched_dep_epoch) AS d FROM train_stop_events e WHERE e.run_id=? AND e.stop_id=? AND e.actual_dep_epoch IS NOT NULL AND e.sched_dep_epoch IS NOT NULL", run.ID, run.OriginStopID.Or(""))
	rows := db.Query("SELECT e.arr_delay_sec AS d FROM train_stop_events e JOIN train_runs r ON r.id=e.run_id WHERE r.train_number=? AND e.stop_id=r.destination_stop_id AND e.arr_delay_sec IS NOT NULL AND e.actual_arr_epoch>? ORDER BY e.actual_arr_epoch DESC LIMIT 20", run.TrainNumber, core.NowF()-14*86400_000)
	if len(rows) >= 3 {
		ds := make([]float64, len(rows))
		for i, r := range rows {
			ds[i] = r.N("d")
		}
		sort.Float64s(ds)
		hist = core.F64(ds[len(ds)/2])
	}
	if o != nil {
		origin = core.F64(core.JSRound(o.N("d") / 1000))
	}
	return
}

func operatorEtaVelocity(db *core.DB, runID float64) (drift, accel core.NullF) {
	rows := db.Query("SELECT operator_eta_epoch, generated_at FROM predictions WHERE run_id=? AND operator_eta_epoch IS NOT NULL ORDER BY generated_at DESC LIMIT 3", runID)
	if len(rows) < 2 {
		return
	}
	rate := func(a, b core.Row) core.NullF {
		dt := (a.N("generated_at") - b.N("generated_at")) / 1000
		if dt < 30 {
			return core.NullF{}
		}
		return core.F64(((a.N("operator_eta_epoch") - b.N("operator_eta_epoch")) / 1000 / dt) * 300)
	}
	d := rate(rows[0], rows[1])
	if !d.Valid {
		return
	}
	if len(rows) >= 3 {
		if d2 := rate(rows[1], rows[2]); d2.Valid {
			accel = core.F64(core.JSRound(d.V - d2.V))
		}
	}
	return core.F64(core.JSRound(d.V)), accel
}

func alertFeatures(db *core.DB, run *store.RunRecord) (onRun, onRoute float64) {
	since := core.NowF() - 24*3600_000
	if r := db.Get("SELECT COUNT(*) AS n FROM service_alerts WHERE run_id=? AND created_at > ?", run.ID, since); r != nil {
		onRun = r.N("n")
	}
	if r := db.Get("SELECT COUNT(*) AS n FROM service_alerts WHERE created_at > ? AND stop_id IN (SELECT stop_id FROM train_stop_events WHERE run_id=?)", since, run.ID); r != nil {
		onRoute = r.N("n")
	}
	return math.Min(onRun, 10), math.Min(onRoute, 10)
}

// networkDelayNow memoizes the network-wide mean delay for 30 s.
func (c *Collector) networkDelayNow() core.NullF {
	now := core.Now()
	if c.netDelaySet && now-c.netDelayAt < 30_000 {
		return c.netDelay
	}
	r := c.db.Get("SELECT AVG(CAST(json_extract(state_json,'$.operatorDelaySec') AS REAL)) AS m FROM train_state WHERE updated_at > ? AND json_extract(state_json,'$.operatorDelaySec') IS NOT NULL", float64(now-10*60_000))
	var v core.NullF
	if r != nil && r.F("m").Valid {
		v = core.F64(core.JSRound(r.N("m")))
	}
	c.netDelay, c.netDelayAt, c.netDelaySet = v, now, true
	return v
}

// recoveryPrediction is heuristic.ts recoveryPrediction.
func recoveryPrediction(st *fusedState, p50 float64) core.NullF {
	if !st.schedArrEpoch.Valid || !st.operatorDelaySec.Valid {
		return core.NullF{}
	}
	return core.F64(core.JSRound(st.operatorDelaySec.V - (p50-st.schedArrEpoch.V)/1000))
}

// ---------------------------------------------------------------- §51 risk notice

type riskConfig struct {
	minPrecedingTrains, evidenceWindowMin   float64
	minMedianRuntimeDeltaSec, minP50MoveSec float64
	requirePersistence, weightSevere        bool
	adaptiveWindow                          bool
}

var defaultRisk = riskConfig{2, 20, 90, 60, false, false, false}

func (c *Collector) loadRiskConfig() riskConfig {
	raw, ok := os.LookupEnv("TRENO_RISK_NOTICE_CONFIG")
	if c.riskCfgSet && c.riskCfgRaw == raw && c.riskCfgHas == ok {
		return c.riskCfg
	}
	cfg := defaultRisk
	if ok && raw != "" {
		if j, err := core.ParseJSON(raw); err == nil {
			if o, isObj := j.(core.Obj); isObj {
				for _, kv := range o {
					num, isNum := kv.V.(float64)
					b, isBool := kv.V.(bool)
					switch kv.K {
					case "minPrecedingTrains":
						if isNum {
							cfg.minPrecedingTrains = num
						}
					case "evidenceWindowMin":
						if isNum {
							cfg.evidenceWindowMin = num
						}
					case "minMedianRuntimeDeltaSec":
						if isNum {
							cfg.minMedianRuntimeDeltaSec = num
						}
					case "minP50MoveSec":
						if isNum {
							cfg.minP50MoveSec = num
						}
					case "requirePersistence":
						if isBool {
							cfg.requirePersistence = b
						}
					case "weightSevereEvidence":
						if isBool {
							cfg.weightSevere = b
						}
					case "adaptiveWindow":
						if isBool {
							cfg.adaptiveWindow = b
						}
					}
				}
			}
		}
	}
	c.riskCfg, c.riskCfgRaw, c.riskCfgHas, c.riskCfgSet = cfg, raw, ok, true
	return cfg
}

func effectiveWindowMin(cfg riskConfig, asOf float64) float64 {
	if cfg.adaptiveWindow {
		h := core.RomeHourOr12(asOf)
		if (h >= 7 && h < 9) || (h >= 17 && h < 19) {
			return core.JSRound(cfg.evidenceWindowMin * 1.5)
		}
	}
	return cfg.evidenceWindowMin
}

type riskEvidence struct {
	trains, severe, cancelled float64
	median                    core.NullF
}

func riskScope(stops []stopEventLite, asOf float64) ([]string, core.NullS) {
	first := -1
	for i, s := range stops {
		// cancelled is not part of the live StopEventLite rows → undefined
		if !s.actualArr.Valid && !s.actualDep.Valid {
			first = i
			break
		}
		served := math.Inf(1)
		if s.actualArr.Valid {
			served = math.Min(served, s.actualArr.V)
		}
		if s.actualDep.Valid {
			served = math.Min(served, s.actualDep.V)
		}
		if served > asOf {
			first = i
			break
		}
	}
	if first < 0 {
		return nil, core.NullS{}
	}
	var ids []string
	start := first - 1
	if start < 0 {
		start = 0
	}
	for i := start; i+1 < len(stops) && i < first+3; i++ {
		ids = append(ids, store.SegmentID(stops[i].stopID, stops[i+1].stopID))
	}
	return ids, core.S(stops[first].stopID)
}

func precedingTrainEvidence(db *core.DB, segIDs []string, next core.NullS, asOf float64, cfg riskConfig) riskEvidence {
	window := effectiveWindowMin(cfg, asOf)
	if len(segIDs) == 0 {
		return riskEvidence{}
	}
	since := asOf - window*60_000
	ph := strings.TrimSuffix(strings.Repeat("?,", len(segIDs)), ",")
	args := make([]any, 0, len(segIDs)+2)
	for _, s := range segIDs {
		args = append(args, s)
	}
	args = append(args, since, asOf)
	rows := db.Query(`SELECT segment_id, entered_at, delay_delta_sec, entry_delay_sec, exit_delay_sec
     FROM segment_observation WHERE segment_id IN (`+ph+`) AND entered_at >= ? AND entered_at <= ? AND delay_delta_sec IS NOT NULL`, args...)
	cancelled := 0.0
	if next.Valid {
		if r := db.Get("SELECT COUNT(*) AS n FROM train_stop_events WHERE stop_id=? AND cancelled=1 AND actual_dep_epoch IS NULL AND sched_dep_epoch >= ? AND sched_dep_epoch <= ?", next, since, asOf); r != nil {
			cancelled = r.N("n")
		}
	}
	var deltas []float64
	severe := 0.0
	for _, r := range rows {
		d := r.F("delay_delta_sec")
		if !d.Valid {
			continue
		}
		deltas = append(deltas, d.V)
		if math.Max(r.F("entry_delay_sec").Or(0), r.F("exit_delay_sec").Or(0)) >= 600 {
			severe++
		}
	}
	ev := riskEvidence{trains: float64(len(deltas)), severe: severe, cancelled: cancelled}
	if len(deltas) > 0 {
		s := append([]float64(nil), deltas...)
		sort.Float64s(s)
		ev.median = store.Quantile(s, 0.5)
	}
	return ev
}

func (c *Collector) liveCorridorEvidence(runID float64, events []stopEventLite) (riskEvidence, core.NullF) {
	cfg := c.loadRiskConfig()
	now := core.NowF()
	ids, next := riskScope(events, now)
	ev := precedingTrainEvidence(c.db, ids, next, now, cfg)
	var persisted core.NullF
	if cfg.requirePersistence {
		if prev, ok := c.riskMemory[runID]; ok && now-prev.ts <= 15*60_000 {
			if prev.median.Valid && prev.median.V >= cfg.minMedianRuntimeDeltaSec {
				persisted = core.F64(1)
			} else {
				persisted = core.F64(0)
			}
		}
	}
	c.riskMemory[runID] = riskMem{ts: now, median: ev.median}
	if len(c.riskMemory) > 4096 {
		for k, v := range c.riskMemory {
			if now-v.ts > 30*60_000 {
				delete(c.riskMemory, k)
			}
		}
	}
	return ev, persisted
}

type riskMem struct {
	ts     float64
	median core.NullF
}

// riskNoticeFromFeatures is heuristic.ts riskNoticeFromFeatures.
func (c *Collector) riskNoticeFromFeatures(f *features, ourP50Delay core.NullF) bool {
	cfg := c.loadRiskConfig()
	weighted := f.corrEvidence
	if cfg.weightSevere {
		weighted = f.corrEvidence + f.corrSevere + f.corrCancelled
	}
	if weighted < cfg.minPrecedingTrains {
		return false
	}
	if !f.corrMedianDelta.Valid || f.corrMedianDelta.V < cfg.minMedianRuntimeDeltaSec {
		return false
	}
	if !ourP50Delay.Valid || ourP50Delay.V < cfg.minP50MoveSec {
		return false
	}
	if cfg.requirePersistence && !(f.corrPersisted.Valid && f.corrPersisted.V == 1) {
		return false
	}
	return true
}
