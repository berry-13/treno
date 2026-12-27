package collector

import (
	"math"
	"sort"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// discover.ts (GOAL.md §64 step 2).

type discoveredRun struct {
	runID                        float64
	trainNumber, serviceDate     string
	schedDepEpoch, schedArrEpoch core.NullF
}

func secondsIntoServiceDay(serviceDate string, nowMs float64) float64 {
	return core.JSRound((nowMs - core.RomeWallToEpoch(serviceDate, 0)) / 1000)
}

// bareTrainNumber is discover.ts bareTrainNumber.
func bareTrainNumber(s core.NullS) core.NullS {
	if !s.Valid {
		return s
	}
	if strings.Contains(s.V, " - ") {
		parts := strings.Split(s.V, " - ")
		last := strings.TrimFunc(parts[len(parts)-1], func(r rune) bool {
			return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0xa0 || r == 0xfeff
		})
		if last != "" {
			return core.S(last)
		}
		return s
	}
	return s
}

// discoverRuns is discover.ts discoverRuns. Unlike the TS (one autocommit
// per ensureRun statement), the caller wraps it in one transaction.
// onMove is told about runs moved to a new timetable.
func discoverRuns(db *core.DB, maxRuns, lookaheadMin, graceMin float64, nowMs float64, onMove func(key string, oldDepSec float64)) []discoveredRun {
	today := core.RomeYmd(int64(nowMs))
	order := []string{}
	found := map[string]discoveredRun{}
	for _, serviceDate := range []string{today, core.YmdPlusDays(today, -1)} {
		nowSec := secondsIntoServiceDay(serviceDate, nowMs)
		for _, t := range gtfs.ActiveTripsOnDate(db, serviceDate) {
			if t.RouteType.Valid && t.RouteType.V != 2 {
				continue
			}
			if !t.DepSec.Valid {
				continue
			}
			number := bareTrainNumber(t.TrainNumber)
			if !number.Valid {
				continue
			}
			depOk := t.DepSec.V <= nowSec+lookaheadMin*60
			arrOk := !t.ArrSec.Valid || nowSec <= t.ArrSec.V+graceMin*60
			if !depOk || !arrOk {
				continue
			}
			key := serviceDate + "|" + number.V
			if _, ok := found[key]; ok {
				continue
			}
			args := store.EnsureRunArgs{
				Operator: "TRENORD", ServiceDate: serviceDate, TrainNumber: number.V, OriginStopID: t.OriginStopID,
				SchedDepSec: t.DepSec, DestinationStopID: t.DestinationStopID, SchedArrSec: t.ArrSec,
				GtfsTripID: core.S(t.TripID), RouteID: t.RouteID, Source: "gtfs",
			}
			if dep := store.RebindRun(db, args, nowMs-graceMin*60_000); dep.Valid {
				onMove(key, dep.V)
			}
			runID := store.EnsureRun(db, args)
			var arr core.NullF
			if t.ArrSec.Valid {
				arr = core.F64(core.RomeWallToEpoch(serviceDate, t.ArrSec.V))
			}
			found[key] = discoveredRun{runID, number.V, serviceDate, core.F64(core.RomeWallToEpoch(serviceDate, t.DepSec.V)), arr}
			order = append(order, key)
		}
	}
	all := make([]discoveredRun, 0, len(order))
	for _, k := range order {
		all = append(all, found[k])
	}
	if float64(len(all)) <= maxRuns {
		return all
	}
	dist := func(r discoveredRun) float64 {
		if r.serviceDate == today {
			return math.Abs(r.schedDepEpoch.Or(0) - nowMs)
		}
		return 9007199254740991 - 1
	}
	sort.SliceStable(all, func(i, j int) bool { return dist(all[i])-dist(all[j]) < 0 })
	n := int(maxRuns)
	if n < 0 {
		n = 0
	}
	return all[:n]
}
