package gtfs

import "github.com/berry-13/treno/collector-go/internal/core"

// ActiveTrip is schedule.ts ActiveTrip.
type ActiveTrip struct {
	TripID            string
	RouteID           core.NullS
	RouteType         core.NullF
	TrainNumber       core.NullS
	OriginStopID      core.NullS
	DestinationStopID core.NullS
	DepSec            core.NullF
	ArrSec            core.NullF
	ValidFrom         core.NullS
	ValidTo           core.NullS
}

func ymdToGtfsDate(ymd string) string { return ymd[0:4] + ymd[5:7] + ymd[8:10] }

// ActiveTripsOnDate is schedule.ts activeTripsOnDate (dedup by train number,
// keeping Map insertion order of first sight).
func ActiveTripsOnDate(db *core.DB, ymd string) []ActiveTrip {
	rows := db.Query(`SELECT s.trip_id, s.route_id, r.route_type, s.train_number, s.origin_stop_id, s.destination_stop_id,
       s.dep_sec, s.arr_sec, s.stop_count, s.valid_from, s.valid_to
     FROM gtfs_trip_summaries s
     JOIN gtfs_trips t ON t.trip_id = s.trip_id
     JOIN gtfs_routes r ON r.route_id = s.route_id
     JOIN gtfs_calendar_dates cd ON cd.service_id = t.service_id
     WHERE cd.date = ? AND cd.exception_type = 1`, ymdToGtfsDate(ymd))
	order := []string{}
	best := map[string]ActiveTrip{}
	covers := func(x ActiveTrip) int {
		if x.ValidFrom.Valid && x.ValidFrom.V <= ymd && x.ValidTo.Valid && ymd <= x.ValidTo.V {
			return 1
		}
		return 0
	}
	for _, r := range rows {
		t := ActiveTrip{
			TripID: r.S("trip_id").V, RouteID: r.S("route_id"), RouteType: r.F("route_type"),
			TrainNumber: r.S("train_number"), OriginStopID: r.S("origin_stop_id"), DestinationStopID: r.S("destination_stop_id"),
			DepSec: r.F("dep_sec"), ArrSec: r.F("arr_sec"), ValidFrom: r.S("valid_from"), ValidTo: r.S("valid_to"),
		}
		key := t.TrainNumber.Or(t.TripID)
		cur, ok := best[key]
		if !ok {
			best[key] = t
			order = append(order, key)
			continue
		}
		a, b := covers(t), covers(cur)
		if a > b || (a == b && t.ValidFrom.Or("") > cur.ValidFrom.Or("")) {
			best[key] = t
		}
	}
	out := make([]ActiveTrip, 0, len(order))
	for _, k := range order {
		out = append(out, best[k])
	}
	return out
}

// a trip discovery can track: a train with a departure time, on a served date
const serviceSQL = `SELECT 1 FROM gtfs_calendar_dates cd
     JOIN gtfs_trips t ON t.service_id = cd.service_id
     JOIN gtfs_trip_summaries s ON s.trip_id = t.trip_id
     JOIN gtfs_routes r ON r.route_id = s.route_id
     WHERE cd.exception_type = 1 AND s.dep_sec IS NOT NULL AND COALESCE(r.route_type, 2) = 2`

// HasService reports whether the timetable has any train on ymd.
func HasService(db *core.DB, ymd string) bool {
	return db.Get(serviceSQL+" AND cd.date = ? LIMIT 1", ymdToGtfsDate(ymd)) != nil
}
