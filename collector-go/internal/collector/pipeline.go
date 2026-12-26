package collector

import (
	"math"
	"regexp"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// pipeline.ts: snapshot → canonical run → observations + stop events →
// fused state → prediction records.

type sourceInfo struct {
	src                   string
	observedAt, fetchedAt core.NullF
	delaySec              core.NullF
	ageSec                core.NullF
	status                core.NullS
}

type provPick struct {
	source       string
	trust        core.NullS
	observedAt   core.NullF
	ageSec       core.NullF
	disagreement core.NullF
	reason       string
}

type fusedStop struct {
	stopID                         string
	stopName                       core.NullS
	stopSeq                        core.NullF
	schedArr, opPredArr, actualArr core.NullF
	arrDelay                       core.NullF
	platform                       core.NullS
	cancelled                      core.NullF
}

type ourEstimate struct {
	p10, p50, p90     float64
	modelVersion      string
	confidence        float64
	recoverySec       core.NullF
	operatorWeight    float64
	statsCoverage     float64
	corridorAdjustSec float64
}

// fusedState is pipeline.ts FusedState.
type fusedState struct {
	runID                             float64
	runCode, trainNumber, serviceDate string
	originID, destID                  core.NullS
	originName, destName              core.NullS
	schedDepEpoch, schedArrEpoch      core.NullF
	status                            string
	operatorDelaySec                  core.NullF
	latestLocation                    any // core.Obj or nil
	latestObservedAt                  core.NullF
	latestSource                      core.NullS
	sources                           []sourceInfo
	spread                            core.NullF
	provDelay, provPos                *provPick
	prevStop                          core.Obj
	nextStop                          core.Obj
	destinationOperatorEta            core.NullF
	confidence                        string
	est                               *ourEstimate
	quality                           []string
	stops                             []fusedStop
}

func (s *fusedState) obj() core.Obj {
	sources := core.Obj{}
	for _, si := range s.sources {
		sources = append(sources, core.KV{K: si.src, V: core.Obj{
			{K: "observedAt", V: si.observedAt}, {K: "fetchedAt", V: si.fetchedAt}, {K: "delaySec", V: si.delaySec},
			{K: "ageSec", V: si.ageSec}, {K: "status", V: si.status},
		}})
	}
	var pd, pp any
	if s.provDelay != nil {
		p := s.provDelay
		pd = core.Obj{{K: "source", V: p.source}, {K: "trust", V: p.trust}, {K: "observedAt", V: p.observedAt}, {K: "ageSec", V: p.ageSec}, {K: "disagreementSeconds", V: p.disagreement}, {K: "reason", V: p.reason}}
	}
	if s.provPos != nil {
		p := s.provPos
		pp = core.Obj{{K: "source", V: p.source}, {K: "trust", V: p.trust}, {K: "observedAt", V: p.observedAt}, {K: "ageSec", V: p.ageSec}, {K: "reason", V: p.reason}}
	}
	var est any
	if s.est != nil {
		e := s.est
		est = core.Obj{{K: "p10", V: e.p10}, {K: "p50", V: e.p50}, {K: "p90", V: e.p90}, {K: "modelVersion", V: e.modelVersion},
			{K: "confidence", V: e.confidence}, {K: "recoverySec", V: e.recoverySec}, {K: "operatorWeight", V: e.operatorWeight},
			{K: "statsCoverage", V: e.statsCoverage}, {K: "corridorAdjustSec", V: e.corridorAdjustSec}}
	}
	stops := make([]any, len(s.stops))
	for i, x := range s.stops {
		stops[i] = core.Obj{{K: "stopId", V: x.stopID}, {K: "stopName", V: x.stopName}, {K: "stopSequence", V: x.stopSeq},
			{K: "schedArrEpoch", V: x.schedArr}, {K: "opPredArrEpoch", V: x.opPredArr}, {K: "actualArrEpoch", V: x.actualArr},
			{K: "arrDelaySec", V: x.arrDelay}, {K: "platformActual", V: x.platform}, {K: "cancelled", V: x.cancelled}}
	}
	quality := s.quality
	if quality == nil {
		quality = []string{}
	}
	var prev, next any
	if s.prevStop != nil {
		prev = s.prevStop
	}
	if s.nextStop != nil {
		next = s.nextStop
	}
	return core.Obj{
		{K: "runId", V: s.runID}, {K: "runCode", V: s.runCode}, {K: "trainNumber", V: s.trainNumber}, {K: "serviceDate", V: s.serviceDate},
		{K: "origin", V: core.Obj{{K: "stopId", V: s.originID}, {K: "name", V: s.originName}}},
		{K: "destination", V: core.Obj{{K: "stopId", V: s.destID}, {K: "name", V: s.destName}}},
		{K: "schedDepEpoch", V: s.schedDepEpoch}, {K: "schedArrEpoch", V: s.schedArrEpoch}, {K: "status", V: s.status},
		{K: "operatorDelaySec", V: s.operatorDelaySec}, {K: "latestLocation", V: s.latestLocation},
		{K: "latestObservedAt", V: s.latestObservedAt}, {K: "latestSource", V: s.latestSource},
		{K: "sources", V: sources}, {K: "sourceDelaySpreadSec", V: s.spread},
		{K: "provenance", V: core.Obj{{K: "delay", V: pd}, {K: "position", V: pp}}},
		{K: "previousStop", V: prev}, {K: "nextStop", V: next}, {K: "destinationOperatorEta", V: s.destinationOperatorEta},
		{K: "confidence", V: s.confidence}, {K: "ourEstimate", V: est}, {K: "quality", V: quality}, {K: "stops", V: stops},
	}
}

// stopName / locationKind read the static GTFS stop table; memoized
// until refreshGtfs swaps the timetable.
func (c *Collector) stopName(id core.NullS) core.NullS {
	if !id.Valid || id.V == "" {
		return core.NullS{}
	}
	if v, ok := c.stopNames[id.V]; ok {
		return v
	}
	var v core.NullS
	if r := c.db.Get("SELECT stop_name FROM gtfs_stops WHERE stop_id=?", id.V); r != nil {
		v = r.S("stop_name")
	}
	c.stopNames[id.V] = v
	c.stopKnown[id.V] = c.db.Get("SELECT stop_id FROM gtfs_stops WHERE stop_id=?", id.V) != nil
	return v
}

func (c *Collector) locationKind(id core.NullS) core.NullS {
	if !id.Valid || id.V == "" {
		return core.NullS{}
	}
	if _, ok := c.stopKnown[id.V]; !ok {
		c.stopName(id)
	}
	if c.stopKnown[id.V] {
		return core.S("station")
	}
	return core.S("reporting_point")
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]`)

func nameKey(n core.NullS) core.NullS {
	if !n.Valid {
		return core.NullS{}
	}
	return core.S(nonAlnum.ReplaceAllString(strings.ToLower(n.V), ""))
}

// resolveRunForSnapshot is pipeline.ts resolveRunForSnapshot, plus: a provider
// still on the departure from before a timetable reload means the moved run.
func (c *Collector) resolveRunForSnapshot(s *providers.Snapshot) float64 {
	db := c.db
	if id := store.ResolveRun(db, s.ServiceDate, s.TrainNumber, s.OriginStopID, s.SchedDepSec); id.Valid {
		return id.V
	}
	if tr := c.tracked[c.key(s.ServiceDate, s.TrainNumber)]; tr != nil && tr.runID.Valid && tr.oldDepSec.Valid &&
		s.SchedDepSec.Valid && math.Abs(tr.oldDepSec.V-s.SchedDepSec.V) <= 600 {
		return tr.runID.V
	}
	return store.EnsureRun(db, store.EnsureRunArgs{
		Operator: s.Operator.Or("TRENORD"), ServiceDate: s.ServiceDate, TrainNumber: s.TrainNumber,
		OriginStopID: s.OriginStopID, SchedDepSec: s.SchedDepSec, DestinationStopID: s.DestinationStopID,
		SchedArrSec: s.SchedArrSec, Source: s.Source,
	})
}

// ingestSnapshot is pipeline.ts ingestSnapshot. Caller holds the lock (and
// the poll transaction).
func (c *Collector) ingestSnapshot(s *providers.Snapshot, fetchedAt float64, snap store.SnapshotInfo) (float64, string, string) {
	db := c.db
	runID := c.resolveRunForSnapshot(s)
	store.MapSourceKey(db, runID, s.Source, s.SourceKey)
	if snap.Changed {
		flags := store.IngestRowFlags(db, runID, fetchedAt, s.Source, s.ObservedAt, s.DelaySeconds)
		var crowd core.NullF
		var crowdLabel core.NullS
		if s.Source == "mia" {
			crowd, crowdLabel = s.Crowding, s.CrowdingLabel
		}
		store.InsertObservation(db, store.ObservationArgs{
			RunID: runID, Ts: fetchedAt, Source: s.Source, ObservedAt: s.ObservedAt, DelaySeconds: s.DelaySeconds,
			LocationID: s.LastLocationID, LocationName: s.LastLocationName, LocationKind: c.locationKind(s.LastLocationID),
			Status: s.Status, RawHash: snap.RelevantHash, QualityFlags: flags, CrowdingPct: crowd, CrowdingLabel: crowdLabel,
		})
		if s.DelaySeconds.Valid {
			store.RecordSourceConflict(db, runID, s.Source, fetchedAt, s.ObservedAt, s.DelaySeconds.V)
		}
	}
	alerts := s.Alerts
	if len(alerts) > 10 {
		alerts = alerts[:10]
	}
	for _, alert := range alerts {
		a := store.AlertArgs{Source: s.Source, RunID: core.F64(runID), Raw: alert}
		switch alert.(type) {
		case core.Obj, []any:
			get := func(k string) any {
				if o, ok := alert.(core.Obj); ok {
					if v, ok := o.Get(k); ok {
						return v
					}
				}
				return core.Undefined
			}
			nn := func(v any) bool { return v != nil && v != core.Undefined }
			t := get("title")
			if !nn(t) {
				t = get("description")
			}
			if !nn(t) {
				t = get("testo")
			}
			ts := ""
			if nn(t) {
				ts = core.JSString(t)
			}
			if ts != "" {
				a.Title = core.S(ts)
			}
			a.Description = core.S(core.UTF16Slice(core.Stringify(alert), 1000))
			if sev := get("severity"); nn(sev) {
				a.Severity = core.S(core.JSString(sev))
			}
		default:
			a.Title = core.S(core.UTF16Slice(core.JSString(alert), 120))
		}
		store.InsertServiceAlert(db, a)
	}

	gtfs := db.Query(`SELECT st.stop_id, st.stop_sequence, st.arrival_sec AS sched_arr, st.departure_sec AS sched_dep, g.stop_name
     FROM gtfs_stop_times st LEFT JOIN gtfs_stops g ON g.stop_id = st.stop_id
     WHERE st.trip_id = (SELECT gtfs_trip_id FROM train_runs WHERE id=?) ORDER BY st.stop_sequence ASC`, runID)
	type gs struct {
		seq, arr, dep core.NullF
	}
	byStop := map[string]gs{}
	ids := map[string]bool{}
	byName := map[string]string{}
	for _, g := range gtfs {
		id := g.S("stop_id").V
		byStop[id] = gs{g.F("stop_sequence"), g.F("sched_arr"), g.F("sched_dep")}
		ids[id] = true
		if k := nameKey(g.S("stop_name")); k.Valid && k.V != "" {
			if _, ok := byName[k.V]; !ok {
				byName[k.V] = id
			}
		}
	}
	for _, st := range s.Stops {
		if !st.StopID.Valid || st.StopID.V == "" {
			continue
		}
		stopID := st.StopID.V
		if !ids[stopID] {
			if k := nameKey(st.StopName); k.Valid {
				if al, ok := byName[k.V]; ok && al != "" {
					stopID = al
				}
			}
		}
		g, hasG := byStop[stopID]
		schedArr, schedDep := st.SchedArrEpoch, st.SchedDepEpoch
		if !schedArr.Valid && hasG && g.arr.Valid {
			schedArr = core.F64(core.RomeWallToEpoch(s.ServiceDate, g.arr.V))
		}
		if !schedDep.Valid && hasG && g.dep.Valid {
			schedDep = core.F64(core.RomeWallToEpoch(s.ServiceDate, g.dep.V))
		}
		seq := st.StopSequence
		if !seq.Valid && hasG {
			seq = g.seq
		}
		store.UpsertStopEvent(db, store.StopEventUpsert{
			RunID: runID, StopID: stopID, StopSequence: seq, SchedArrEpoch: schedArr, SchedDepEpoch: schedDep,
			OpPredArrEpoch: st.OpPredArrEpoch, OpPredDepEpoch: st.OpPredDepEpoch,
			ActualArrEpoch: st.ActualArrEpoch, ActualDepEpoch: st.ActualDepEpoch,
			ArrDelaySec: st.ArrDelaySec, DepDelaySec: st.DepDelaySec,
			PlatformActual: st.Platform, PlatformIsActual: st.PlatformIsActual, Cancelled: st.Cancelled, Source: s.Source,
		})
		if st.ActualArrEpoch.Valid {
			store.FillPredictionOutcomes(db, runID, stopID, st.ActualArrEpoch.V)
		}
	}
	store.DeriveSegmentObservations(db, runID, s.ServiceDate, s.Source)
	c.fuseAndPredict(runID)
	return runID, s.ServiceDate, s.TrainNumber
}

type obsRow struct {
	source                  string
	ts                      float64
	observedAt, delay       core.NullF
	locID, locName, locKind core.NullS
	status                  core.NullS
}

func (o obsRow) eff() float64 { return o.observedAt.Or(o.ts) }

// fuseRunState is pipeline.ts fuseRunState.
func (c *Collector) fuseRunState(run *store.RunRecord) *fusedState {
	db := c.db
	now := core.NowF()
	evRows := db.Query("SELECT stop_id, stop_sequence, sched_arr_epoch, op_pred_arr_epoch, actual_arr_epoch, actual_dep_epoch, arr_delay_sec, platform_actual, cancelled FROM train_stop_events WHERE run_id=? ORDER BY stop_sequence ASC, sched_arr_epoch ASC", run.ID)
	var latest []obsRow
	for _, src := range []string{"mia", "viaggiatreno"} {
		r := db.Get("SELECT source, ts, observed_at, delay_seconds, location_id, location_name, location_kind, status FROM train_observations WHERE run_id=? AND source=? ORDER BY ts DESC LIMIT 1", run.ID, src)
		if r != nil {
			latest = append(latest, obsRow{r.S("source").V, r.N("ts"), r.F("observed_at"), r.F("delay_seconds"), r.S("location_id"), r.S("location_name"), r.S("location_kind"), r.S("status")})
		}
	}
	st := &fusedState{runID: run.ID, runCode: run.TrainNumber + "@" + run.ServiceDate, trainNumber: run.TrainNumber, serviceDate: run.ServiceDate}
	var freshest *obsRow
	var delays []float64
	for i := range latest {
		o := latest[i]
		st.sources = append(st.sources, sourceInfo{src: o.source, observedAt: o.observedAt, fetchedAt: core.F64(o.ts), delaySec: o.delay, ageSec: core.F64(core.JSRound((now - o.eff()) / 1000)), status: o.status})
		if o.delay.Valid {
			delays = append(delays, o.delay.V)
		}
		if freshest == nil || o.eff() > freshest.eff() {
			freshest = &latest[i]
		}
	}
	if len(delays) >= 2 {
		mx, mn := math.Inf(-1), math.Inf(1)
		for _, d := range delays {
			mx, mn = math.Max(mx, d), math.Min(mn, d)
		}
		st.spread = core.F64(mx - mn)
	}
	health := map[string]string{}
	for _, h := range store.ProviderHealthStates(db) {
		health[h[0]] = healthState(h[1])
	}
	var delayC, posC []trustCandidate
	for _, o := range latest {
		if o.delay.Valid {
			delayC = append(delayC, trustCandidate{source: o.source, value: o.delay.V, observedAt: core.F64(o.eff())})
		}
		posC = append(posC, trustCandidate{source: o.source, value: core.Obj{{K: "id", V: o.locID}, {K: "name", V: o.locName}, {K: "kind", V: o.locKind}}, observedAt: core.F64(o.eff())})
	}
	dp := resolveTrust("current_delay", delayC, health, 60)
	pp := resolveTrust("position", posC, health, 0)
	age := func(n core.NullF) core.NullF {
		if !n.Valid {
			return n
		}
		return core.F64(core.JSRound((now - n.V) / 1000))
	}
	if dp.chosen != nil {
		st.provDelay = &provPick{dp.chosen.source, dp.chosen.trust, dp.chosen.observedAt, age(dp.chosen.observedAt), dp.disagreement, dp.reason}
		st.operatorDelaySec = core.F64(dp.chosen.value.(float64))
	}
	if pp.chosen != nil {
		st.provPos = &provPick{source: pp.chosen.source, trust: pp.chosen.trust, observedAt: pp.chosen.observedAt, ageSec: age(pp.chosen.observedAt), reason: pp.reason}
		st.latestLocation = pp.chosen.value
		st.latestObservedAt = pp.chosen.observedAt
		st.latestSource = core.S(pp.chosen.source)
	}

	type ev struct {
		id                                       string
		seq, schedArr, opPredArr, actArr, actDep core.NullF
		arrDelay                                 core.NullF
		plat                                     core.NullS
		canc                                     core.NullF
	}
	events := make([]ev, len(evRows))
	for i, r := range evRows {
		events[i] = ev{r.S("stop_id").V, r.F("stop_sequence"), r.F("sched_arr_epoch"), r.F("op_pred_arr_epoch"), r.F("actual_arr_epoch"), r.F("actual_dep_epoch"), r.F("arr_delay_sec"), r.S("platform_actual"), r.F("cancelled")}
	}
	var passed []ev
	for _, e := range events {
		if e.actArr.Valid || e.actDep.Valid {
			passed = append(passed, e)
		}
	}
	var prev *ev
	if len(passed) > 0 {
		prev = &passed[len(passed)-1]
	}
	prevArr := 0.0
	if prev != nil {
		prevArr = prev.actArr.Or(0)
	}
	var next *ev
	for i := range events {
		e := events[i]
		if !e.actArr.Valid && !(e.canc.Valid && e.canc.V == 1) && (!e.schedArr.Valid || e.schedArr.V >= prevArr) {
			next = &events[i]
			break
		}
	}
	var dest *ev
	if len(events) > 0 {
		dest = &events[len(events)-1]
	}
	st.schedArrEpoch = run.SchedArrEpoch
	if !st.schedArrEpoch.Valid && dest != nil {
		st.schedArrEpoch = dest.schedArr
	}
	if dest != nil {
		st.destinationOperatorEta = dest.opPredArr
	}
	allArrived := len(events) > 0
	anyCancelled := false
	for _, e := range events {
		c1 := e.canc.Valid && e.canc.V == 1
		if !(e.actArr.Valid || c1) {
			allArrived = false
		}
		if c1 {
			anyCancelled = true
		}
	}
	dep := run.SchedDepEpoch
	var obsStatus core.NullS
	if freshest != nil {
		obsStatus = freshest.status
	}
	os := obsStatus.Or("\x00")
	switch {
	case anyCancelled || os == "C" || os == "ST":
		st.status = "cancelled"
	case allArrived || os == "A":
		st.status = "arrived"
	case os == "V" || len(passed) > 0:
		st.status = "running"
	case os == "N" || os == "PG":
		st.status = "scheduled"
	case dep.Valid && now < dep.V:
		st.status = "scheduled"
	case dep.Valid:
		st.status = "running"
	default:
		st.status = "unknown"
	}
	st.confidence = "LOW"
	freshAge := math.Inf(1)
	if freshest != nil {
		freshAge = core.JSRound((now - freshest.eff()) / 1000)
	}
	nsrc := len(st.sources)
	if nsrc >= 2 && freshAge < 120 && (!st.spread.Valid || st.spread.V <= 120) {
		st.confidence = "HIGH"
	} else if nsrc >= 1 && freshAge < 600 && (!st.spread.Valid || st.spread.V <= 600) {
		st.confidence = "MEDIUM"
	}
	if st.spread.Valid && st.spread.V > 300 {
		st.quality = append(st.quality, "SOURCE_CONFLICT")
	}
	if core.Finite(freshAge) && freshAge > 600 {
		st.quality = append(st.quality, "STALE_SOURCE")
	}
	st.originID, st.destID = run.OriginStopID, run.DestinationStopID
	st.originName, st.destName = c.stopName(run.OriginStopID), c.stopName(run.DestinationStopID)
	st.schedDepEpoch = run.SchedDepEpoch
	if prev != nil {
		st.prevStop = core.Obj{{K: "stopId", V: prev.id}, {K: "name", V: c.stopName(core.S(prev.id))}, {K: "actualArrEpoch", V: prev.actArr}}
	}
	if next != nil {
		st.nextStop = core.Obj{{K: "stopId", V: next.id}, {K: "name", V: c.stopName(core.S(next.id))}, {K: "schedArrEpoch", V: next.schedArr}, {K: "opPredArrEpoch", V: next.opPredArr}}
	}
	for _, e := range events {
		st.stops = append(st.stops, fusedStop{e.id, c.stopName(core.S(e.id)), e.seq, e.schedArr, e.opPredArr, e.actArr, e.arrDelay, e.plat, e.canc})
	}
	return st
}

// fuseAndPredict is pipeline.ts fuseAndPredict.
func (c *Collector) fuseAndPredict(runID float64) *fusedState {
	db := c.db
	run := store.GetRun(db, runID)
	if run == nil {
		panic("fuseAndPredict: missing run " + core.FormatNumber(runID))
	}
	st := c.fuseRunState(run)
	rows := db.Query("SELECT stop_id, stop_sequence, sched_arr_epoch, sched_dep_epoch, actual_arr_epoch, actual_dep_epoch FROM train_stop_events WHERE run_id=? ORDER BY stop_sequence ASC, sched_arr_epoch ASC", runID)
	events := make([]stopEventLite, len(rows))
	for i, r := range rows {
		events[i] = stopEventLite{r.S("stop_id").V, r.F("sched_arr_epoch"), r.F("sched_dep_epoch"), r.F("actual_arr_epoch"), r.F("actual_dep_epoch")}
	}
	pred := c.predictHeuristic(run, st, events)
	residual := c.getResidualModel()
	if pred != nil && residual != nil && st.schedArrEpoch.Valid {
		f := &pred.f
		fi := featureInput{
			generatedAt: core.NowF(), schedArrEpoch: st.schedArrEpoch, operatorEtaEpoch: st.destinationOperatorEta,
			ourP50: pred.p50, ourP10: pred.p10, ourP90: pred.p90, anchorKind: f.anchorKind,
			remainingSegments: f.remainingSegments, statsCoverage: f.statsCoverage, corridorAdjustSec: f.corridorAdjustSec,
			operatorWeight: f.operatorWeight, independentP50: core.F64(f.independentP50),
			originDepDelay: f.originDepDelaySec, trainHistoryDelay: f.trainHistoryDelaySec, networkDelay: f.networkDelaySec,
			operatorEtaDrift: f.operatorEtaDriftSec, alertsRun: core.F64(f.alertsRun24h), alertsRoute: core.F64(f.alertsRoute24h),
			precipMm: f.precipMm, strikeActive: f.strikeActive, eventHoursToStart: f.eventHoursToStart, holiday: core.F64(f.holiday),
			upstreamMaxDelay: f.upstreamStopMaxDelaySec, upstreamDelayed: f.upstreamStopDelayedCnt,
			routeEncSec: core.F64(routeEncodingFor(residual, run.RouteID)), etaAccelSec: f.etaAccelSec, delaySourceSpread: f.delaySourceSpreadSec,
		}
		cr := applyResidual(residual, fi, pred.p10, pred.p50, pred.p90)
		f.hasBase, f.baseP10, f.baseP50, f.baseP90, f.correctionSec = true, pred.p10, pred.p50, pred.p90, cr.correctionSec
		pred.p10, pred.p50, pred.p90, pred.modelVersion = cr.p10, cr.p50, cr.p90, residualModelVersion
	}
	if pred != nil {
		st.est = &ourEstimate{pred.p10, pred.p50, pred.p90, pred.modelVersion, pred.confidence, recoveryPrediction(st, pred.p50), pred.f.operatorWeight, pred.f.statsCoverage, pred.f.corridorAdjustSec}
	}
	store.SaveState(db, runID, core.Stringify(st.obj()))

	risk := false
	if pred != nil {
		var d core.NullF
		if st.schedArrEpoch.Valid {
			d = core.F64((pred.p50 - st.schedArrEpoch.V) / 1000)
		}
		risk = c.riskNoticeFromFeatures(&pred.f, d)
	}
	c.notifyWatchers(runID, st, risk)

	if pred != nil && st.destID.Valid && st.destID.V != "" {
		last := db.Get("SELECT our_p50, operator_eta_epoch, generated_at FROM predictions WHERE run_id=? ORDER BY generated_at DESC LIMIT 1", runID)
		moved := func(a, b core.NullF) bool { return !a.Valid || !b.Valid || math.Abs(a.V-b.V) > 30_000 }
		due := last == nil || moved(last.F("our_p50"), core.F64(pred.p50)) || moved(last.F("operator_eta_epoch"), st.destinationOperatorEta) || core.NowF()-last.N("generated_at") > 120_000
		if due {
			store.RecordPrediction(db, store.PredictionArgs{
				ModelVersion: pred.modelVersion, RunID: runID, StopID: st.destID.V, GeneratedAt: core.NowF(),
				SchedArrEpoch: st.schedArrEpoch, OperatorEta: st.destinationOperatorEta,
				P10: core.F64(pred.p10), P50: core.F64(pred.p50), P90: core.F64(pred.p90), Confidence: core.F64(pred.confidence),
				FeaturesJSON: core.S(core.Stringify(pred.f.obj())),
			})
		}
	}
	return st
}

// stateSummaryLine is pipeline.ts stateSummaryLine.
func stateSummaryLine(s *fusedState) string {
	dep := "?"
	if s.schedDepEpoch.Valid {
		dep = core.ISO(s.schedDepEpoch.V)
	}
	delay := "?"
	if s.operatorDelaySec.Valid {
		sign := ""
		if s.operatorDelaySec.V >= 0 {
			sign = "+"
		}
		delay = sign + core.SecondsToHms(s.operatorDelaySec.V)
	}
	return s.trainNumber + "@" + s.serviceDate + " " + s.status + " dep=" + dep + " delay=" + delay + " conf=" + s.confidence
}
