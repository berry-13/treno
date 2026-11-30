package gtfs

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// LoadAtmGtfsZip is gtfs/atm.ts loadAtmGtfsZip (stop_times streamed).
func LoadAtmGtfsZip(db *core.DB, zipBytes []byte) error {
	sum := sha256.Sum256(zipBytes)
	sha := hex.EncodeToString(sum[:])
	store.EnsureAtmTables(db)
	prev := db.Get("SELECT sha256, counts_json FROM atm_feed_versions ORDER BY id DESC LIMIT 1")
	if prev != nil && prev.S("sha256").V == sha {
		return nil
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return err
	}
	small := map[string]string{}
	for _, n := range []string{"stops.txt", "routes.txt", "trips.txt", "calendar.txt", "calendar_dates.txt"} {
		if b, ok, err := readZipMember(zr, n); ok && err == nil {
			small[n] = strFromU8(b)
		} else if err != nil {
			return err
		}
	}
	read := func(name string) string {
		s, ok := small[name]
		if !ok {
			panic(fmt.Errorf("atm gtfs zip missing file: %s", name))
		}
		return s
	}
	counts := core.Obj{}
	err = core.Catch(func() {
		db.Begin()
		defer func() {
			if r := recover(); r != nil {
				db.Rollback()
				panic(r)
			}
		}()
		for _, q := range []string{"DELETE FROM atm_feed_versions", "DELETE FROM atm_stops", "DELETE FROM atm_routes", "DELETE FROM atm_trips", "DELETE FROM atm_stop_times", "DELETE FROM atm_calendar_dates"} {
			db.Run(q)
		}
		{
			t := NewTable(read("stops.txt"))
			iID, iName, iLat, iLon := t.IndexOf("stop_id"), t.IndexOf("stop_name"), t.IndexOf("stop_lat"), t.IndexOf("stop_lon")
			for _, r := range t.Rows {
				name := any(nil)
				if v, ok := cell(r, iName); ok {
					name = v
				}
				db.Run("INSERT OR REPLACE INTO atm_stops VALUES(?,?,?,?)", strOrEmpty(r, iID), name, numOrNull(r, iLat), numOrNull(r, iLon))
			}
			counts = append(counts, core.KV{K: "stops", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(read("routes.txt"))
			iID, iSn, iLn, iTy := t.IndexOf("route_id"), t.IndexOf("route_short_name"), t.IndexOf("route_long_name"), t.IndexOf("route_type")
			for _, r := range t.Rows {
				db.Run("INSERT OR REPLACE INTO atm_routes VALUES(?,?,?,?)", strOrEmpty(r, iID), strOrNull(r, iSn), strOrNull(r, iLn), numOrNull(r, iTy))
			}
			counts = append(counts, core.KV{K: "routes", V: float64(len(t.Rows))})
		}
		{
			t := NewTable(read("trips.txt"))
			iID, iRoute, iSvc := t.IndexOf("trip_id"), t.IndexOf("route_id"), t.IndexOf("service_id")
			for _, r := range t.Rows {
				route, svc := any(nil), any(nil)
				if v, ok := cell(r, iRoute); ok {
					route = v
				}
				if v, ok := cell(r, iSvc); ok {
					svc = v
				}
				db.Run("INSERT OR REPLACE INTO atm_trips VALUES(?,?,?)", strOrEmpty(r, iID), route, svc)
			}
			counts = append(counts, core.KV{K: "trips", V: float64(len(t.Rows))})
		}
		{
			var st *zip.File
			for _, f := range zr.File {
				if f.Name == "stop_times.txt" {
					st = f
				}
			}
			if st == nil {
				panic(fmt.Errorf("atm gtfs zip missing file: stop_times.txt"))
			}
			rc, err := st.Open()
			if err != nil {
				panic(err)
			}
			defer rc.Close()
			n, skipped, header := 0, 0, false
			streamCsvRows(rc, func(fields []string) {
				if !header {
					header = true
					return
				}
				for _, v := range fields {
					if strings.Contains(v, `"`) {
						skipped++
						return
					}
				}
				if len(fields) < 4 {
					return
				}
				get := func(i int) (string, bool) { return cell(fields, i) }
				trip, _ := get(0)
				arr, aok := get(1)
				dep, dok := get(2)
				stop, _ := get(3)
				seq, sok := get(4)
				if !sok {
					seq = "0"
				}
				db.Run("INSERT OR REPLACE INTO atm_stop_times VALUES(?,?,?,?,?)", trip, core.StringToNumber(seq), stop, hmsToSec(arr, aok).Any(), hmsToSec(dep, dok).Any())
				n++
			})
			counts = append(counts, core.KV{K: "stop_times", V: float64(n)})
			if skipped > 0 {
				core.Warn("atm gtfs: skipped malformed stop_times lines", core.F("skippedQuoted", float64(skipped)))
			}
		}
		if cal, ok := small["calendar.txt"]; ok {
			t := NewTable(cal)
			iSvc, iStart, iEnd := t.IndexOf("service_id"), t.IndexOf("start_date"), t.IndexOf("end_date")
			flags := []int{}
			allFlags := true
			for _, f := range []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"} {
				i := t.IndexOf(f)
				flags = append(flags, i)
				if i < 0 {
					allFlags = false
				}
			}
			parse := func(d string) int64 {
				tm, err := time.Parse("20060102", d)
				if err != nil {
					return 1 << 62
				}
				return tm.UnixMilli()
			}
			for _, r := range t.Rows {
				svc := strOrEmpty(r, iSvc)
				start, sok := cell(r, iStart)
				end, eok := cell(r, iEnd)
				if iStart < 0 || iEnd < 0 || !sok || !eok || !allFlags {
					continue
				}
				for ts := parse(start); ts <= parse(end); ts += 86400_000 {
					d := time.UnixMilli(ts).UTC()
					dow := (int(d.Weekday()) + 6) % 7
					if v, _ := cell(r, flags[dow]); v == "1" {
						db.Run("INSERT OR REPLACE INTO atm_calendar_dates VALUES(?,?,?)", svc, d.Format("20060102"), 1)
					}
				}
			}
		}
		if cd, ok := small["calendar_dates.txt"]; ok {
			t := NewTable(cd)
			iSvc, iDate, iEx := t.IndexOf("service_id"), t.IndexOf("date"), t.IndexOf("exception_type")
			for _, r := range t.Rows {
				ex := any(float64(1))
				if iEx >= 0 {
					ex = numOrNull(r, iEx)
				}
				db.Run("INSERT OR REPLACE INTO atm_calendar_dates VALUES(?,?,?)", strOrEmpty(r, iSvc), strOrEmpty(r, iDate), ex)
			}
		}
		db.Commit()
	})
	if err != nil {
		return err
	}
	db.Run("INSERT INTO atm_feed_versions(sha256, loaded_at, counts_json) VALUES(?,?,?)", sha, core.NowF(), core.Stringify(counts))
	fields := append([]core.KV{core.F("sha256", sha[:12])}, counts...)
	core.Info("atm gtfs: loaded", fields...)
	return nil
}

// streamCsvRows is atm.ts streamCsvRows over a reader.
func streamCsvRows(r io.Reader, onRow func([]string)) {
	br := bufio.NewReaderSize(r, 1<<20)
	var fields []string
	var field strings.Builder
	inQuotes, started, first := false, false, true
	emit := func() {
		if len(fields) > 0 || field.Len() > 0 || started {
			fields = append(fields, field.String())
			if first {
				first = false
				fields[0] = strings.TrimPrefix(fields[0], "\uFEFF")
			}
			onRow(fields)
		}
		fields = nil
		field.Reset()
		started = false
	}
	var pendingQuote bool
	for {
		c, err := br.ReadByte()
		if err != nil {
			break
		}
		if pendingQuote {
			pendingQuote = false
			if c == '"' {
				field.WriteByte('"')
				continue
			}
			inQuotes = false
		}
		if inQuotes {
			if c == '"' {
				pendingQuote = true
			} else {
				field.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inQuotes = true
			started = true
		case ',':
			fields = append(fields, field.String())
			field.Reset()
		case '\r':
		case '\n':
			emit()
		default:
			field.WriteByte(c)
			started = true
		}
	}
	emit()
}

// EnsureAtmSchedule is atm.ts ensureAtmSchedule (24h cached download).
// fetch is providers.FetchAtmGtfsZip (passed in to avoid an import cycle).
func EnsureAtmSchedule(dataDir string, db *core.DB, fetch func() []byte, cachePath string) bool {
	_ = os.MkdirAll(filepath.Join(dataDir, "gtfs"), 0o755)
	need := false
	if st, err := os.Stat(cachePath); err != nil {
		need = true
	} else if core.Now()-st.ModTime().UnixMilli() > 24*3600_000 {
		need = true
	}
	var buf []byte
	if need {
		b := fetch()
		if b == nil {
			core.Warn("atm gtfs: no feed url configured or download rejected — staying rail-only")
			return false
		}
		buf = b
		_ = os.WriteFile(cachePath, buf, 0o644)
	} else {
		b, err := os.ReadFile(cachePath)
		if err != nil {
			return false
		}
		buf = b
	}
	db.Lock()
	defer db.Unlock()
	if err := LoadAtmGtfsZip(db, buf); err != nil {
		core.Warn("atm gtfs: load failed — staying rail-only", core.F("error", "Error: "+err.Error()))
		return false
	}
	return true
}
