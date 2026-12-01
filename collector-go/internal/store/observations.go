package store

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"regexp"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// ObservationArgs is observations.ts ObservationArgs.
type ObservationArgs struct {
	RunID         float64
	Ts            float64
	Source        string
	ObservedAt    core.NullF
	DelaySeconds  core.NullF
	LocationID    core.NullS
	LocationName  core.NullS
	LocationKind  core.NullS
	Status        core.NullS
	RawHash       core.NullS
	QualityFlags  []string
	CrowdingPct   core.NullF
	CrowdingLabel core.NullS
}

func flagsJSON(f []string) core.NullS {
	if len(f) == 0 {
		return core.NullS{}
	}
	return core.S(core.Stringify(f))
}

// InsertObservation is observations.ts insertObservation.
func InsertObservation(db *core.DB, a ObservationArgs) {
	qf := flagsJSON(a.QualityFlags)
	db.Run("INSERT INTO train_observations(run_id, ts, source, observed_at, delay_seconds, location_id, location_name, location_kind, status, raw_hash, quality_flags, crowding_pct, crowding_label) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		a.RunID, a.Ts, a.Source, a.ObservedAt, a.DelaySeconds, a.LocationID, a.LocationName, a.LocationKind, a.Status, a.RawHash, qf, a.CrowdingPct, a.CrowdingLabel)
	CH.Queue("train_observations", core.Obj{
		{K: "ts", V: DN(a.Ts)}, {K: "run_id", V: a.RunID}, {K: "source", V: a.Source},
		{K: "observed_at", V: D(a.ObservedAt)}, {K: "delay_seconds", V: a.DelaySeconds},
		{K: "location_id", V: a.LocationID}, {K: "location_name", V: a.LocationName},
		{K: "status", V: a.Status}, {K: "quality_flags", V: qf},
		{K: "crowding_pct", V: a.CrowdingPct}, {K: "crowding_label", V: a.CrowdingLabel},
	})
	if a.LocationName.Valid && strings.TrimFunc(a.LocationName.V, isWS) != "" {
		seen := a.ObservedAt
		if !seen.Valid {
			seen = core.F64(a.Ts)
		}
		UpsertRailLocation(db, RailLocationUpsert{Key: RailLocationKey(a.LocationName.V), Name: a.LocationName.V, SeenAt: seen})
	}
}

// StopEventUpsert is observations.ts StopEventUpsert.
type StopEventUpsert struct {
	RunID                          float64
	StopID                         string
	StopSequence                   core.NullF
	SchedArrEpoch, SchedDepEpoch   core.NullF
	OpPredArrEpoch, OpPredDepEpoch core.NullF
	ActualArrEpoch, ActualDepEpoch core.NullF
	ArrDelaySec, DepDelaySec       core.NullF
	PlatformSched, PlatformActual  core.NullS
	PlatformIsActual               core.NullB
	Cancelled                      core.NullB
	Source                         string
}

// UpsertStopEvent is observations.ts upsertStopEvent.
func UpsertStopEvent(db *core.DB, e StopEventUpsert) {
	existing := db.Get("SELECT stop_sequence, actual_arr_epoch, platform_actual FROM train_stop_events WHERE run_id=? AND stop_id=?", e.RunID, e.StopID)
	var exSeq, exArr core.NullF
	var exPlat core.NullS
	if existing != nil {
		exSeq, exArr, exPlat = existing.F("stop_sequence"), existing.F("actual_arr_epoch"), existing.S("platform_actual")
	}
	seq := core.Coalesce(exSeq, e.StopSequence, core.F64(0)).V
	actualArr := core.Coalesce(e.ActualArrEpoch, exArr)
	platformActual := core.CoalesceS(e.PlatformActual, exPlat)
	db.Run(`INSERT INTO train_stop_events(run_id, stop_id, stop_sequence, sched_arr_epoch, sched_dep_epoch, op_pred_arr_epoch, op_pred_dep_epoch, actual_arr_epoch, actual_dep_epoch, arr_delay_sec, dep_delay_sec, platform_sched, platform_actual, platform_is_actual, cancelled, source, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(run_id, stop_id, stop_sequence) DO UPDATE SET
  op_pred_arr_epoch=excluded.op_pred_arr_epoch,
  op_pred_dep_epoch=excluded.op_pred_dep_epoch,
  actual_arr_epoch=excluded.actual_arr_epoch,
  actual_dep_epoch=excluded.actual_dep_epoch,
  arr_delay_sec=COALESCE(excluded.arr_delay_sec, arr_delay_sec),
  dep_delay_sec=COALESCE(excluded.dep_delay_sec, dep_delay_sec),
  platform_actual=excluded.platform_actual,
  platform_is_actual=excluded.platform_is_actual,
  cancelled=COALESCE(excluded.cancelled, cancelled),
  source=excluded.source,
  updated_at=excluded.updated_at`,
		e.RunID, e.StopID, seq, e.SchedArrEpoch, e.SchedDepEpoch, e.OpPredArrEpoch, e.OpPredDepEpoch, actualArr, e.ActualDepEpoch,
		e.ArrDelaySec, e.DepDelaySec, e.PlatformSched, platformActual, e.PlatformIsActual.Int01(), e.Cancelled.Int01(), e.Source, core.NowF())
	CH.Queue("train_stop_events", core.Obj{
		{K: "run_id", V: e.RunID}, {K: "stop_id", V: e.StopID}, {K: "stop_sequence", V: seq},
		{K: "sched_arr_epoch", V: D(e.SchedArrEpoch)}, {K: "sched_dep_epoch", V: D(e.SchedDepEpoch)},
		{K: "op_pred_arr_epoch", V: D(e.OpPredArrEpoch)}, {K: "op_pred_dep_epoch", V: D(e.OpPredDepEpoch)},
		{K: "actual_arr_epoch", V: D(actualArr)}, {K: "actual_dep_epoch", V: D(e.ActualDepEpoch)},
		{K: "arr_delay_sec", V: e.ArrDelaySec}, {K: "dep_delay_sec", V: e.DepDelaySec},
		{K: "platform_sched", V: e.PlatformSched}, {K: "platform_actual", V: platformActual},
		{K: "cancelled", V: e.Cancelled.Int01()},
		{K: "source", V: e.Source}, {K: "updated_at", V: DN(core.NowF())},
	})
}

// SaveState is observations.ts saveState.
func SaveState(db *core.DB, runID float64, stateJSON string) {
	db.Run("INSERT INTO train_state(run_id, state_json, updated_at) VALUES(?,?,?) ON CONFLICT(run_id) DO UPDATE SET state_json=excluded.state_json, updated_at=excluded.updated_at", runID, stateJSON, core.NowF())
}

// HealthUpdate is observations.ts HealthUpdate.
type HealthUpdate struct {
	OK           bool
	LatencyMs    core.NullF
	Error        core.NullS
	Changed      bool
	BackoffUntil core.NullF
}

// UpdateProviderHealth is observations.ts updateProviderHealth.
func UpdateProviderHealth(db *core.DB, source string, u HealthUpdate) {
	now := core.NowF()
	okN, errN := 0.0, 1.0
	var lastOk, lastErr core.NullF
	var lastError core.NullS
	if u.OK {
		okN, errN = 1, 0
		lastOk = core.F64(now)
	} else {
		lastErr = core.F64(now)
		lastError = core.CoalesceS(u.Error, core.S("unknown error"))
	}
	change := 0.0
	if u.Changed {
		change = core.NowF()
	}
	db.Run(`INSERT INTO provider_health(source, ok_count, err_count, last_ok_at, last_err_at, last_error, last_latency_ms, last_change_at, consecutive_errors, paused_until, state)
VALUES(?,?,?,?,?,?,?,?,0,?,'UNKNOWN')
ON CONFLICT(source) DO UPDATE SET
  ok_count=ok_count+excluded.ok_count,
  err_count=err_count+excluded.err_count,
  last_ok_at=CASE WHEN excluded.ok_count>0 THEN excluded.last_ok_at ELSE last_ok_at END,
  last_err_at=CASE WHEN excluded.err_count>0 THEN excluded.last_err_at ELSE last_err_at END,
  last_error=CASE WHEN excluded.err_count>0 THEN excluded.last_error ELSE last_error END,
  last_latency_ms=COALESCE(excluded.last_latency_ms, last_latency_ms),
  last_change_at=CASE WHEN excluded.last_change_at>0 THEN excluded.last_change_at ELSE last_change_at END,
  consecutive_errors=CASE WHEN excluded.ok_count>0 THEN 0 ELSE consecutive_errors+1 END,
  paused_until=excluded.paused_until,
  state=CASE WHEN excluded.ok_count>0 THEN 'HEALTHY' WHEN consecutive_errors+1>=5 THEN 'PAUSED' ELSE 'DEGRADED' END`,
		source, okN, errN, lastOk, lastErr, lastError, u.LatencyMs, change, u.BackoffUntil.Or(0))
}

// ProviderHealthStates returns (source, state) rows ORDER BY source.
func ProviderHealthStates(db *core.DB) [][2]string {
	var out [][2]string
	for _, r := range db.Query("SELECT * FROM provider_health ORDER BY source") {
		out = append(out, [2]string{r.S("source").V, r.S("state").V})
	}
	return out
}

// PredictionArgs is the recordPrediction argument.
type PredictionArgs struct {
	ModelVersion  string
	RunID         float64
	StopID        string
	GeneratedAt   float64
	SchedArrEpoch core.NullF
	OperatorEta   core.NullF
	P10, P50, P90 core.NullF
	Confidence    core.NullF
	FeaturesJSON  core.NullS
}

// RecordPrediction is observations.ts recordPrediction.
func RecordPrediction(db *core.DB, p PredictionArgs) float64 {
	r := db.Run("INSERT INTO predictions(model_version, run_id, stop_id, generated_at, sched_arr_epoch, operator_eta_epoch, our_p10, our_p50, our_p90, confidence, features_json) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		p.ModelVersion, p.RunID, p.StopID, p.GeneratedAt, p.SchedArrEpoch, p.OperatorEta, p.P10, p.P50, p.P90, p.Confidence, p.FeaturesJSON)
	id := float64(r.LastInsertID)
	CH.Queue("predictions", core.Obj{
		{K: "id", V: id}, {K: "model_version", V: p.ModelVersion}, {K: "run_id", V: p.RunID}, {K: "stop_id", V: p.StopID},
		{K: "generated_at", V: DN(p.GeneratedAt)}, {K: "sched_arr_epoch", V: D(p.SchedArrEpoch)},
		{K: "operator_eta_epoch", V: D(p.OperatorEta)}, {K: "our_p10", V: D(p.P10)}, {K: "our_p50", V: D(p.P50)}, {K: "our_p90", V: D(p.P90)},
		{K: "confidence", V: p.Confidence}, {K: "features_json", V: p.FeaturesJSON},
	})
	return id
}

// AlertArgs is the insertServiceAlert argument; Raw is the JSON value.
type AlertArgs struct {
	Source      string
	RunID       core.NullF
	StopID      core.NullS
	Title       core.NullS
	Description core.NullS
	Severity    core.NullS
	StartEpoch  core.NullF
	EndEpoch    core.NullF
	Raw         any
}

// InsertServiceAlert is observations.ts insertServiceAlert (content-hash dedup).
func InsertServiceAlert(db *core.DB, a AlertArgs) {
	raw := core.Stringify(a.Raw)
	runStr := "null"
	if a.RunID.Valid {
		runStr = core.FormatNumber(a.RunID.V)
	}
	h := sha256.Sum256([]byte(a.Source + "|" + runStr + "|" + raw))
	hash := hex.EncodeToString(h[:])
	now := core.NowF()
	r := db.Run("INSERT OR IGNORE INTO service_alerts(source, run_id, stop_id, title, description, severity, start_epoch, end_epoch, payload_hash, raw_json, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		a.Source, a.RunID, a.StopID, a.Title, a.Description, a.Severity, a.StartEpoch, a.EndEpoch, hash, raw, now)
	if r.Changes == 1 {
		CH.Queue("service_alerts", core.Obj{
			{K: "id", V: float64(r.LastInsertID)}, {K: "source", V: a.Source}, {K: "run_id", V: a.RunID}, {K: "stop_id", V: a.StopID},
			{K: "title", V: a.Title}, {K: "description", V: a.Description}, {K: "severity", V: a.Severity},
			{K: "start_epoch", V: D(a.StartEpoch)}, {K: "end_epoch", V: D(a.EndEpoch)},
			{K: "payload_hash", V: hash}, {K: "raw_json", V: raw}, {K: "created_at", V: DN(core.NowF())},
		})
	}
}

// FillPredictionOutcomes is observations.ts fillPredictionOutcomes.
func FillPredictionOutcomes(db *core.DB, runID float64, stopID string, actualArr float64) {
	preds := db.Query("SELECT id, operator_eta_epoch, our_p50 FROM predictions WHERE run_id=? AND stop_id=? AND generated_at<=? AND id NOT IN (SELECT prediction_id FROM prediction_outcomes)", runID, stopID, actualArr)
	for _, p := range preds {
		var opErr, ourErr core.NullF
		if v := p.F("operator_eta_epoch"); v.Valid {
			opErr = core.F64(core.JSRound((actualArr - v.V) / 1000))
		}
		if v := p.F("our_p50"); v.Valid {
			ourErr = core.F64(core.JSRound((actualArr - v.V) / 1000))
		}
		db.Run("INSERT OR REPLACE INTO prediction_outcomes(prediction_id, actual_arr_epoch, operator_error_sec, our_error_sec, recorded_at) VALUES(?,?,?,?,?)", p.N("id"), actualArr, opErr, ourErr, core.NowF())
		CH.Queue("prediction_outcomes", core.Obj{
			{K: "prediction_id", V: p.N("id")}, {K: "actual_arr_epoch", V: DN(actualArr)},
			{K: "operator_error_sec", V: opErr}, {K: "our_error_sec", V: ourErr}, {K: "recorded_at", V: DN(core.NowF())},
		})
	}
}

func isWS(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// ---------------------------------------------------------------- rail locations

var nonAlnumLower = regexp.MustCompile(`[^a-z0-9]+`)
var edgeDash = regexp.MustCompile(`^-+|-+$`)

// RailLocationKey is railLocations.ts railLocationKey.
func RailLocationKey(name string) string {
	s := strings.TrimFunc(strings.ToLower(name), isWS)
	s = nonAlnumLower.ReplaceAllString(s, "-")
	s = edgeDash.ReplaceAllString(s, "")
	if s == "" {
		return "unnamed"
	}
	return s
}

// ClassifyLocationName is railLocations.ts classifyLocationName.
func ClassifyLocationName(name string) string {
	n := strings.ToLower(name)
	if strings.Contains(n, "bivio") {
		return "BIVIO"
	}
	if strings.Contains(n, "diramazione") || strings.Contains(n, "giunzione") {
		return "JUNCTION"
	}
	return "UNKNOWN_REPORTING_POINT"
}

// RailLocationUpsert is the live-hook subset of railLocations.ts RailLocationUpsert.
type RailLocationUpsert struct {
	Key, Name string
	SeenAt    core.NullF
}

// UpsertRailLocation is railLocations.ts upsertRailLocation (live path).
func UpsertRailLocation(db *core.DB, u RailLocationUpsert) {
	db.Run(`INSERT INTO rail_locations(key, name, type, lat, lon, first_seen, last_seen, observation_count, updated_at)
VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(key) DO UPDATE SET
  type=CASE
    WHEN excluded.type IS NULL THEN rail_locations.type
    WHEN rail_locations.type='PASSENGER_STATION' AND excluded.type='UNKNOWN_REPORTING_POINT' THEN rail_locations.type
    ELSE excluded.type END,
  lat=COALESCE(excluded.lat, rail_locations.lat),
  lon=COALESCE(excluded.lon, rail_locations.lon),
  first_seen=CASE WHEN rail_locations.first_seen IS NULL OR excluded.first_seen < rail_locations.first_seen THEN excluded.first_seen ELSE rail_locations.first_seen END,
  last_seen=CASE WHEN rail_locations.last_seen IS NULL OR excluded.last_seen > rail_locations.last_seen THEN excluded.last_seen ELSE rail_locations.last_seen END,
  observation_count=COALESCE(rail_locations.observation_count,0)+COALESCE(excluded.observation_count,0),
  updated_at=COALESCE(excluded.updated_at, rail_locations.updated_at)`,
		u.Key, u.Name, ClassifyLocationName(u.Name), nil, nil, u.SeenAt, u.SeenAt, 1.0, core.NowF())
}

var _ = math.Abs
