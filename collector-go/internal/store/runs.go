package store

import (
	"fmt"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// EnsureRunArgs is runs.ts EnsureRunArgs (RunKey + enrichment).
type EnsureRunArgs struct {
	Operator          string
	ServiceDate       string
	TrainNumber       string
	OriginStopID      core.NullS
	SchedDepSec       core.NullF
	DestinationStopID core.NullS
	SchedArrSec       core.NullF
	GtfsTripID        core.NullS
	RouteID           core.NullS
	Source            string
}

// RunKeyStr is ids.ts runKeyStr.
func RunKeyStr(a EnsureRunArgs) string {
	dep := "?"
	if a.SchedDepSec.Valid {
		dep = core.FormatNumber(a.SchedDepSec.V)
		if l := core.UTF16Len(dep); l < 6 {
			dep = strings.Repeat("0", 6-l) + dep
		}
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s", a.Operator, a.ServiceDate, a.TrainNumber, a.OriginStopID.Or("?"), dep)
}

func epochOrNull(date string, sec core.NullF) core.NullF {
	if !sec.Valid {
		return core.NullF{}
	}
	return core.F64(core.RomeWallToEpoch(date, sec.V))
}

// EnsureRun is runs.ts ensureRun.
func EnsureRun(db *core.DB, a EnsureRunArgs) float64 {
	key := RunKeyStr(a)
	now := core.NowF()
	ins := db.Run("INSERT OR IGNORE INTO train_runs(run_key, operator, service_date, train_number, origin_stop_id, destination_stop_id, sched_dep_sec, sched_arr_sec, sched_dep_epoch, sched_arr_epoch, gtfs_trip_id, route_id, first_seen_source, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		key, a.Operator, a.ServiceDate, a.TrainNumber, a.OriginStopID, a.DestinationStopID,
		a.SchedDepSec, a.SchedArrSec,
		epochOrNull(a.ServiceDate, a.SchedDepSec), epochOrNull(a.ServiceDate, a.SchedArrSec),
		a.GtfsTripID, a.RouteID, a.Source, now)
	isNew := ins.Changes == 1
	run := db.Get("SELECT id, destination_stop_id, gtfs_trip_id, route_id FROM train_runs WHERE run_key=?", key)
	if run == nil {
		run = db.Get("SELECT id, destination_stop_id, gtfs_trip_id, route_id FROM train_runs WHERE operator=? AND service_date=? AND train_number=? AND (origin_stop_id=? OR origin_stop_id IS NULL) AND (sched_dep_sec=? OR sched_dep_sec IS NULL) ORDER BY sched_dep_sec IS NULL LIMIT 1",
			a.Operator, a.ServiceDate, a.TrainNumber, a.OriginStopID, a.SchedDepSec)
	}
	if run == nil {
		panic(fmt.Errorf("ensureRun: failed to create run for %s", key))
	}
	id := run.N("id")
	db.Run("UPDATE train_runs SET destination_stop_id=COALESCE(destination_stop_id,?), sched_arr_sec=COALESCE(sched_arr_sec,?), gtfs_trip_id=COALESCE(gtfs_trip_id,?), route_id=COALESCE(route_id,?), last_activity_at=? WHERE id=?",
		a.DestinationStopID, a.SchedArrSec, a.GtfsTripID, a.RouteID, now, id)
	enriched := !isNew && ((a.DestinationStopID.Valid && !run.S("destination_stop_id").Valid) ||
		(a.GtfsTripID.Valid && !run.S("gtfs_trip_id").Valid) ||
		(a.RouteID.Valid && !run.S("route_id").Valid))
	if isNew || enriched {
		if full := db.Get("SELECT * FROM train_runs WHERE id=?", id); full != nil {
			CH.Queue("train_runs", core.Obj{
				{K: "run_id", V: full.N("id")}, {K: "run_key", V: full.S("run_key")}, {K: "train_number", V: full.S("train_number")},
				{K: "service_date", V: full.S("service_date")}, {K: "operator", V: full.S("operator")},
				{K: "origin_stop_id", V: full.S("origin_stop_id")}, {K: "destination_stop_id", V: full.S("destination_stop_id")},
				{K: "sched_dep_epoch", V: D(full.F("sched_dep_epoch"))}, {K: "sched_arr_epoch", V: D(full.F("sched_arr_epoch"))},
				{K: "gtfs_trip_id", V: full.S("gtfs_trip_id")}, {K: "route_id", V: full.S("route_id")},
				{K: "first_seen_source", V: full.S("first_seen_source")}, {K: "created_at", V: DN(full.N("created_at"))},
			})
		}
	}
	return id
}

// RebindRun moves a run still under way (arrival >= liveAfter) from a trip
// that a timetable reload removed, retimed or took off that date to its trip in the new timetable, so the
// EnsureRun that follows finds it instead of creating a second run for the
// same train. The cleared columns are filled (and mirrored) by EnsureRun.
// It returns the departure the moved run had before (null if none moved).
func RebindRun(db *core.DB, a EnsureRunArgs, liveAfter float64) core.NullF {
	key := RunKeyStr(a)
	old := db.Get(`SELECT id, sched_dep_sec FROM train_runs r WHERE service_date=? AND train_number=? AND operator=? AND sched_arr_epoch>=?
     AND gtfs_trip_id IS NOT NULL AND NOT EXISTS (
       SELECT 1 FROM gtfs_trip_summaries s JOIN gtfs_trips t ON t.trip_id=s.trip_id
       JOIN gtfs_calendar_dates cd ON cd.service_id=t.service_id AND cd.date=replace(r.service_date,'-','') AND cd.exception_type=1
       WHERE s.trip_id=r.gtfs_trip_id AND s.dep_sec IS r.sched_dep_sec AND s.origin_stop_id IS r.origin_stop_id)
     ORDER BY run_key=? DESC, last_activity_at DESC LIMIT 1`, a.ServiceDate, a.TrainNumber, a.Operator, liveAfter, key)
	if old == nil {
		return core.NullF{}
	}
	// OR IGNORE: the new key may already belong to a run a provider created
	moved := db.Run(`UPDATE OR IGNORE train_runs SET run_key=?, origin_stop_id=?, sched_dep_sec=?, sched_dep_epoch=?, sched_arr_epoch=?,
     destination_stop_id=NULL, sched_arr_sec=NULL, gtfs_trip_id=NULL, route_id=NULL WHERE id=?`,
		key, a.OriginStopID, a.SchedDepSec, epochOrNull(a.ServiceDate, a.SchedDepSec), epochOrNull(a.ServiceDate, a.SchedArrSec), old.N("id"))
	if moved.Changes == 0 {
		return core.NullF{}
	}
	// polls never rewrite the scheduled times of a stored stop; actuals stay
	for _, s := range db.Query("SELECT stop_id, arrival_sec, departure_sec FROM gtfs_stop_times WHERE trip_id=?", a.GtfsTripID) {
		db.Run("UPDATE train_stop_events SET sched_arr_epoch=COALESCE(?,sched_arr_epoch), sched_dep_epoch=COALESCE(?,sched_dep_epoch) WHERE run_id=? AND stop_id=?",
			epochOrNull(a.ServiceDate, s.F("arrival_sec")), epochOrNull(a.ServiceDate, s.F("departure_sec")), old.N("id"), s.S("stop_id"))
	}
	return old.F("sched_dep_sec")
}

// MapSourceKey is runs.ts mapSourceKey.
func MapSourceKey(db *core.DB, runID float64, source, sourceKey string) {
	db.Run("INSERT OR IGNORE INTO train_run_sources(run_id, source, source_key, last_resolved_at) VALUES(?,?,?,?)", runID, source, sourceKey, core.NowF())
	db.Run("UPDATE train_run_sources SET last_resolved_at=? WHERE run_id=? AND source=? AND source_key=?", core.NowF(), runID, source, sourceKey)
}

// ResolveRun is runs.ts resolveRun (tolerance 600 s).
func ResolveRun(db *core.DB, serviceDate, trainNumber string, originStopID core.NullS, schedDepSec core.NullF) core.NullF {
	const tol = 600.0
	if exact := db.Get("SELECT id FROM train_runs WHERE service_date=? AND train_number=? AND origin_stop_id IS ? AND sched_dep_sec IS ?", serviceDate, trainNumber, originStopID, schedDepSec); exact != nil {
		return core.F64(exact.N("id"))
	}
	rows := db.Query("SELECT id, sched_dep_sec, origin_stop_id FROM train_runs WHERE service_date=? AND train_number=?", serviceDate, trainNumber)
	var cands []float64
	for _, r := range rows {
		if !schedDepSec.Valid {
			cands = append(cands, r.N("id"))
			continue
		}
		d := r.F("sched_dep_sec")
		if d.Valid {
			diff := d.V - schedDepSec.V
			if diff < 0 {
				diff = -diff
			}
			if diff <= tol {
				cands = append(cands, r.N("id"))
			}
		}
	}
	uniq := map[float64]bool{}
	for _, c := range cands {
		uniq[c] = true
	}
	if len(uniq) == 1 {
		return core.F64(cands[0])
	}
	return core.NullF{}
}

// RunRecord is runs.ts RunRecord (the columns the pipeline reads).
type RunRecord struct {
	ID                float64
	RunKey            string
	Operator          string
	ServiceDate       string
	TrainNumber       string
	OriginStopID      core.NullS
	DestinationStopID core.NullS
	SchedDepSec       core.NullF
	SchedArrSec       core.NullF
	SchedDepEpoch     core.NullF
	SchedArrEpoch     core.NullF
	GtfsTripID        core.NullS
	RouteID           core.NullS
}

// GetRun loads a run row (SELECT * FROM train_runs WHERE id=?).
func GetRun(db *core.DB, id float64) *RunRecord {
	r := db.Get("SELECT * FROM train_runs WHERE id=?", id)
	if r == nil {
		return nil
	}
	return &RunRecord{
		ID: r.N("id"), RunKey: r.S("run_key").V, Operator: r.S("operator").V, ServiceDate: r.S("service_date").V,
		TrainNumber: r.S("train_number").V, OriginStopID: r.S("origin_stop_id"), DestinationStopID: r.S("destination_stop_id"),
		SchedDepSec: r.F("sched_dep_sec"), SchedArrSec: r.F("sched_arr_sec"), SchedDepEpoch: r.F("sched_dep_epoch"),
		SchedArrEpoch: r.F("sched_arr_epoch"), GtfsTripID: r.S("gtfs_trip_id"), RouteID: r.S("route_id"),
	}
}
