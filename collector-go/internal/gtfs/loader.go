package gtfs

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/store"
)

var ymdRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
var gtfsDateRe = regexp.MustCompile(`^\d{8}$`)

func parseValidity(serviceID string) (core.NullS, core.NullS) {
	parts := strings.Split(serviceID, "-")
	if len(parts) >= 3 {
		to := parts[len(parts)-1]
		from := parts[len(parts)-2]
		if ymdRe.MatchString(from) && ymdRe.MatchString(to) {
			return core.S(from), core.S(to)
		}
	}
	return core.NullS{}, core.NullS{}
}

// hmsToSec is loader.ts / atm.ts hmsToSec.
func hmsToSec(v string, ok bool) core.NullF {
	if !ok || v == "" {
		return core.NullF{}
	}
	parts := strings.Split(v, ":")
	if len(parts) < 2 {
		return core.NullF{}
	}
	h := core.StringToNumber(parts[0])
	m := core.StringToNumber(parts[1])
	s := 0.0
	if len(parts) > 2 {
		s = core.StringToNumber(parts[2])
	}
	if !core.Finite(h) || !core.Finite(m) {
		return core.NullF{}
	}
	if !core.Finite(s) {
		s = 0
	}
	return core.F64(h*3600 + m*60 + s)
}

func gtfsDateToIso(d string) (string, bool) {
	if gtfsDateRe.MatchString(d) {
		return d[0:4] + "-" + d[4:6] + "-" + d[6:8], true
	}
	return "", false
}

// strFromU8 is fflate strFromU8 (TextDecoder: BOM stripped, invalid → U+FFFD).
func strFromU8(b []byte) string {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

func readZipMember(zr *zip.Reader, name string) ([]byte, bool, error) {
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				return nil, true, err
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			return b, true, err
		}
	}
	return nil, false, nil
}

func numOrNull(r []string, i int) any {
	if i < 0 {
		return nil
	}
	v, ok := cell(r, i)
	if !ok {
		return core.StringToNumber("undefined") // Number(undefined) = NaN → NULL
	}
	return core.StringToNumber(v)
}

func strOrNull(r []string, i int) any {
	if i < 0 {
		return nil
	}
	v, ok := cell(r, i)
	if !ok {
		return nil
	}
	return v
}

func strOrEmpty(r []string, i int) string {
	v, _ := cell(r, i)
	return v
}

// LoadGtfsZip is loader.ts loadGtfsZip, in one transaction. Unlike the TS it
// rejects (and rolls back) a feed without trains, or one that would drop
// today's service while the current timetable has it. Caller holds the DB lock.
func LoadGtfsZip(db *core.DB, zipBytes []byte) error {
	sum := sha256.Sum256(zipBytes)
	sha := hex.EncodeToString(sum[:])
	store.EnsureGtfsTables(db)
	prev := db.Get("SELECT sha256, counts_json, feed_start, feed_end FROM gtfs_feed_versions ORDER BY id DESC LIMIT 1")
	if prev != nil && prev.S("sha256").V == sha {
		core.Info("gtfs: zip unchanged, skipping reload", core.F("sha256", sha[:12]))
		return nil
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return err
	}
	read := func(name string) (string, error) {
		b, ok, err := readZipMember(zr, name)
		if !ok {
			return "", fmt.Errorf("gtfs zip missing file: %s", name)
		}
		if err != nil {
			return "", err
		}
		return strFromU8(b), nil
	}
	today := core.RomeYmd(core.Now())
	hadToday := HasService(db, today)
	counts := core.Obj{}
	validities := map[string][2]core.NullS{}
	var feedStart, feedEnd core.NullS

	err = core.Catch(func() {
		db.Begin()
		defer func() {
			if r := recover(); r != nil {
				db.Rollback()
				panic(r)
			}
		}()
		for _, q := range []string{"DELETE FROM gtfs_feed_versions", "DELETE FROM gtfs_stops", "DELETE FROM gtfs_routes", "DELETE FROM gtfs_trips", "DELETE FROM gtfs_stop_times", "DELETE FROM gtfs_calendar_dates", "DELETE FROM gtfs_trip_summaries"} {
			db.Run(q)
		}
		{
			t := NewTable(core.MustS(read("stops.txt")))
			iID, iName, iLat, iLon, iURL := t.IndexOf("stop_id"), t.IndexOf("stop_name"), t.IndexOf("stop_lat"), t.IndexOf("stop_lon"), t.IndexOf("stop_url")
			for _, r := range t.Rows {
				name := any(nil)
				if v, ok := cell(r, iName); ok {
					name = v
				}
				db.Run("INSERT OR REPLACE INTO gtfs_stops VALUES(?,?,?,?,?)", strOrEmpty(r, iID), name, numOrNull(r, iLat), numOrNull(r, iLon), strOrNull(r, iURL))
			}
			counts = append(counts, core.KV{K: "stops", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(core.MustS(read("routes.txt")))
			iID, iAg, iSn, iLn, iTy := t.IndexOf("route_id"), t.IndexOf("agency_id"), t.IndexOf("route_short_name"), t.IndexOf("route_long_name"), t.IndexOf("route_type")
			for _, r := range t.Rows {
				db.Run("INSERT OR REPLACE INTO gtfs_routes VALUES(?,?,?,?,?)", strOrEmpty(r, iID), strOrNull(r, iAg), strOrNull(r, iSn), strOrNull(r, iLn), numOrNull(r, iTy))
			}
			counts = append(counts, core.KV{K: "routes", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(core.MustS(read("trips.txt")))
			iID, iRoute, iSvc, iSn := t.IndexOf("trip_id"), t.IndexOf("route_id"), t.IndexOf("service_id"), t.IndexOf("trip_short_name")
			for _, r := range t.Rows {
				tripID := strOrEmpty(r, iID)
				serviceID := strOrEmpty(r, iSvc)
				route := any(nil)
				if v, ok := cell(r, iRoute); ok {
					route = v
				}
				db.Run("INSERT OR REPLACE INTO gtfs_trips VALUES(?,?,?,?)", tripID, route, serviceID, strOrNull(r, iSn))
				f, to := parseValidity(serviceID)
				validities[tripID] = [2]core.NullS{f, to}
			}
			counts = append(counts, core.KV{K: "trips", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(core.MustS(read("stop_times.txt")))
			iTrip, iSeq, iStop, iArr, iDep := t.IndexOf("trip_id"), t.IndexOf("stop_sequence"), t.IndexOf("stop_id"), t.IndexOf("arrival_time"), t.IndexOf("departure_time")
			for _, r := range t.Rows {
				seq, ok := cell(r, iSeq)
				if !ok {
					seq = "0"
				}
				av, aok := cell(r, iArr)
				dv, dok := cell(r, iDep)
				db.Run("INSERT OR REPLACE INTO gtfs_stop_times VALUES(?,?,?,?,?)", strOrEmpty(r, iTrip), core.StringToNumber(seq), strOrEmpty(r, iStop), hmsToSec(av, aok).Any(), hmsToSec(dv, dok).Any())
			}
			counts = append(counts, core.KV{K: "stop_times", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(core.MustS(read("calendar_dates.txt")))
			iSvc, iDate, iEx := t.IndexOf("service_id"), t.IndexOf("date"), t.IndexOf("exception_type")
			for _, r := range t.Rows {
				if iEx >= 0 {
					if v, ok := cell(r, iEx); !ok || v != "1" {
						continue
					}
				}
				d := strOrEmpty(r, iDate)
				if iso, ok := gtfsDateToIso(d); ok {
					if !feedStart.Valid || iso < feedStart.V {
						feedStart = core.S(iso)
					}
					if !feedEnd.Valid || iso > feedEnd.V {
						feedEnd = core.S(iso)
					}
				}
				ex := any(float64(1))
				if iEx >= 0 {
					ex = numOrNull(r, iEx)
				}
				db.Run("INSERT OR REPLACE INTO gtfs_calendar_dates VALUES(?,?,?)", strOrEmpty(r, iSvc), d, ex)
			}
			counts = append(counts, core.KV{K: "calendar_dates", V: float64(len(t.Rows))})
		}
		buildTripSummaries(db, validities)
		if db.Get(serviceSQL+" LIMIT 1") == nil {
			panic(errors.New("gtfs feed has no train service"))
		}
		if hadToday && !HasService(db, today) {
			panic(fmt.Errorf("gtfs feed has no train service for today (%s), the current timetable does", today))
		}
		db.Run("INSERT INTO gtfs_feed_versions(sha256, loaded_at, counts_json, feed_start, feed_end) VALUES(?,?,?,?,?)", sha, core.NowF(), core.Stringify(counts), feedStart, feedEnd)
		db.Commit()
	})
	if err != nil {
		return err
	}
	fields := []core.KV{core.F("sha256", sha[:12])}
	fields = append(fields, counts...)
	fields = append(fields, core.F("feedStart", feedStart), core.F("feedEnd", feedEnd))
	core.Info("gtfs: loaded", fields...)
	return nil
}

func buildTripSummaries(db *core.DB, validities map[string][2]core.NullS) {
	trips := db.Query("SELECT trip_id, route_id, trip_short_name, service_id FROM gtfs_trips")
	for _, t := range trips {
		tripID := t.S("trip_id").V
		first := db.Get("SELECT stop_id, departure_sec, arrival_sec, stop_sequence FROM gtfs_stop_times WHERE trip_id=? ORDER BY stop_sequence ASC LIMIT 1", tripID)
		last := db.Get("SELECT stop_id, departure_sec, arrival_sec, stop_sequence FROM gtfs_stop_times WHERE trip_id=? ORDER BY stop_sequence DESC LIMIT 1", tripID)
		cnt := db.Get("SELECT COUNT(*) AS c FROM gtfs_stop_times WHERE trip_id=?", tripID)
		var vFrom, vTo core.NullS
		if t.S("service_id").V != "" { // JS truthiness of service_id
			if v, ok := validities[tripID]; ok {
				vFrom, vTo = v[0], v[1]
			}
		}
		get := func(r *core.Row, c string) any {
			if r == nil {
				return nil
			}
			return r.V(c)
		}
		c := 0.0
		if cnt != nil {
			c = cnt.N("c")
		}
		db.Run("INSERT OR REPLACE INTO gtfs_trip_summaries(trip_id, route_id, train_number, origin_stop_id, destination_stop_id, origin_seq, destination_seq, stop_count, dep_sec, arr_sec, valid_from, valid_to) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
			tripID, t.V("route_id"), t.V("trip_short_name"),
			get(first, "stop_id"), get(last, "stop_id"),
			get(first, "stop_sequence"), get(last, "stop_sequence"), c,
			get(first, "departure_sec"), get(last, "arrival_sec"),
			vFrom, vTo)
	}
}
