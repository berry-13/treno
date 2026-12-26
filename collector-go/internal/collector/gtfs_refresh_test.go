package collector

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

type testTrip struct{ id, number, dep, arr, date string }

func feedZip(t *testing.T, stopName string, trips ...testTrip) []byte {
	t.Helper()
	files := map[string]string{
		"stops.txt":          "stop_id,stop_name,stop_lat,stop_lon\nS1," + stopName + ",45,9\nS2,Beta,45.1,9.1\n",
		"routes.txt":         "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A,R1,R1,2\n",
		"trips.txt":          "trip_id,route_id,trip_short_name,service_id\n",
		"stop_times.txt":     "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n",
		"calendar_dates.txt": "service_id,date,exception_type\n",
	}
	for _, x := range trips {
		files["trips.txt"] += x.id + ",R1,R1 - " + x.number + "," + x.id + "\n"
		files["stop_times.txt"] += x.id + "," + x.dep + "," + x.dep + ",S1,1\n" + x.id + "," + x.arr + "," + x.arr + ",S2,2\n"
		files["calendar_dates.txt"] += x.id + "," + x.date + ",1\n"
	}
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// gtfsFixture is a collector at 12:00 Rome on 2026-12-12 with trains 100 and
// 200 under way; serve is what the next download returns.
type gtfsFixture struct {
	*Collector
	t     *testing.T
	serve func() (int, []byte, error)
	log   *os.File
}

func newGtfsFixture(t *testing.T) *gtfsFixture {
	t.Helper()
	setNow("2026-12-12", 12)
	logf, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	oldLog, oldGet := core.LogOut, gtfs.HTTPGet
	core.LogOut = logf
	f := &gtfsFixture{t: t, log: logf}
	gtfs.HTTPGet = func(_, _, _ string) (int, []byte, error) { return f.serve() }
	cfg := core.Config{DataDir: t.TempDir(), MaxTrackedRuns: 80, RunCooldownMinutes: 15}
	db, err := gtfs.OpenTrenoDb(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.Collector = New(db, cfg, nil)
	t.Cleanup(func() {
		f.wg.Wait()
		db.Close()
		core.LogOut, gtfs.HTTPGet = oldLog, oldGet
		core.SetFixedNow(0)
	})
	f.serve = ok(feedZip(t, "Alpha",
		testTrip{"100-old", "100", "11:30:00", "12:30:00", "20261212"},
		testTrip{"200-old", "200", "11:40:00", "12:40:00", "20261212"}))
	if err := gtfs.EnsureScheduleLoaded(cfg, db); err != nil {
		t.Fatal(err)
	}
	db.Lock()
	defer db.Unlock()
	f.refreshDiscovery()
	if len(f.tracked) != 2 || f.stopName(core.S("S1")).V != "Alpha" {
		t.Fatalf("setup: tracked %d", len(f.tracked))
	}
	return f
}

func setNow(ymd string, hour float64) { core.SetFixedNow(int64(core.RomeWallToEpoch(ymd, hour*3600))) }

func ok(b []byte) func() (int, []byte, error) {
	return func() (int, []byte, error) { return 200, b, nil }
}

// refresh forces a due refresh and waits for it while other goroutines keep
// running discovery, as overlapping ticks do.
func (f *gtfsFixture) refresh() {
	f.db.Lock()
	f.nextGtfsRefreshAt = core.NowF()
	f.refreshGtfs(core.NowF())
	f.db.Unlock()
	for i := 0; i < 5; i++ {
		f.spawn(f.refreshDiscovery)
	}
	f.wg.Wait()
}

func (f *gtfsFixture) logged(s string) int {
	b, err := os.ReadFile(f.log.Name())
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Count(string(b), s)
}

func (f *gtfsFixture) runs() float64 { return f.db.Get("SELECT COUNT(*) AS n FROM train_runs").N("n") }

const noServiceMsg = "timetable has no train service for today"

func TestGtfsRefreshSwapsTimetable(t *testing.T) {
	f := newGtfsFixture(t)
	id100, id200 := f.tracked["2026-12-12|100"].runID, f.tracked["2026-12-12|200"].runID
	f.db.Run("INSERT INTO train_stop_events(run_id, stop_id, stop_sequence, sched_dep_epoch, actual_dep_epoch) VALUES(?,'S1',1,1,2)", id100)
	// 100: new trip id and 5 min later; 200: gone; 300: new
	next := feedZip(t, "Alpha Nuova",
		testTrip{"100-new", "100", "11:35:00", "12:35:00", "20261212"},
		testTrip{"300-new", "300", "12:10:00", "13:00:00", "20261212"})
	f.serve = ok(next)
	f.refresh()

	if len(f.tracked) != 3 || len(f.order) != 3 || f.runs() != 3 {
		t.Fatalf("tracked %d, order %d, runs %v; want 3 each", len(f.tracked), len(f.order), f.runs())
	}
	tr := f.tracked["2026-12-12|100"]
	if tr.runID != id100 || tr.schedDepEpoch.V != core.RomeWallToEpoch("2026-12-12", 11*3600+35*60) {
		t.Fatalf("train 100 not carried over: %+v", tr)
	}
	r := f.db.Get("SELECT gtfs_trip_id, sched_dep_sec, sched_arr_sec FROM train_runs WHERE id=?", id100)
	if r.S("gtfs_trip_id").V != "100-new" || r.N("sched_dep_sec") != 11*3600+35*60 || r.N("sched_arr_sec") != 12*3600+35*60 {
		t.Fatalf("run 100 not rebound: %+v", r)
	}
	ev := f.db.Get("SELECT sched_dep_epoch, actual_dep_epoch FROM train_stop_events WHERE run_id=?", id100)
	if ev.N("sched_dep_epoch") != tr.schedDepEpoch.V || ev.N("actual_dep_epoch") != 2 {
		t.Fatalf("stop schedule not moved to the new timetable: %+v", ev)
	}
	if f.tracked["2026-12-12|200"].runID != id200 {
		t.Fatal("train 200 lost")
	}
	if f.stopName(core.S("S1")).V != "Alpha Nuova" {
		t.Fatal("stale stop name after the swap")
	}
	if f.nextGtfsRefreshAt != core.NowF()+gtfsRefreshMs {
		t.Fatal("next refresh is not a day away")
	}
	if b, _ := os.ReadFile(zipPathOf(f)); !bytes.Equal(b, next) {
		t.Fatal("new feed not cached")
	}
}

func TestRefreshMovesRunsWhoseTripIDStays(t *testing.T) {
	retimed := testTrip{"100-old", "100", "11:35:00", "12:35:00", "20261212"}
	replaced := testTrip{"100-new", "100", "11:35:00", "12:35:00", "20261212"}
	otherDay := testTrip{"100-old", "100", "11:30:00", "12:30:00", "20261213"}
	for name, trips := range map[string][]testTrip{"retimed": {retimed}, "kept on another date": {otherDay, replaced}} {
		t.Run(name, func(t *testing.T) {
			f := newGtfsFixture(t)
			id := f.tracked["2026-12-12|100"].runID
			f.serve = ok(feedZip(t, "Alpha", trips...))
			f.refresh()
			r := f.db.Get("SELECT sched_dep_sec FROM train_runs WHERE id=?", id)
			if f.runs() != 2 || f.tracked["2026-12-12|100"].runID != id || r.N("sched_dep_sec") != 11*3600+35*60 {
				t.Fatalf("run not moved: %v runs, %+v", f.runs(), r)
			}
		})
	}
}

// two trains sharing a number on one day are not merged
func TestDiscoveryKeepsSameNumberTrainsApart(t *testing.T) {
	f := newGtfsFixture(t)
	f.db.Lock()
	defer f.db.Unlock()
	f.db.Run("INSERT INTO gtfs_trips VALUES('100-b','R1','100-b','X2 - 100')")
	f.db.Run("INSERT INTO gtfs_calendar_dates VALUES('100-b','20261212',1)")
	a := store.EnsureRunArgs{Operator: "TRENORD", ServiceDate: "2026-12-12", TrainNumber: "100", OriginStopID: core.S("S2"),
		SchedDepSec: core.F64(12 * 3600), SchedArrSec: core.F64(13 * 3600), GtfsTripID: core.S("100-b")}
	if dep := store.RebindRun(f.db, a, 0); dep.Valid {
		t.Fatal("a train still in the timetable was moved")
	}
}

func TestProviderOnOldTimesKeepsTheMovedRun(t *testing.T) {
	f := newGtfsFixture(t)
	id := f.tracked["2026-12-12|100"].runID.V
	f.serve = ok(feedZip(t, "Alpha", testTrip{"100-new", "100", "11:55:00", "12:55:00", "20261212"}))
	f.refresh()
	f.db.Lock()
	defer f.db.Unlock()
	for _, dep := range []float64{11*3600 + 30*60, 11*3600 + 55*60} { // old, then new departure
		s := &providers.Snapshot{Source: "mia", ServiceDate: "2026-12-12", TrainNumber: "100", OriginStopID: core.S("S1"), SchedDepSec: core.F64(dep)}
		if got := f.resolveRunForSnapshot(s); got != id {
			t.Fatalf("departure %v resolved to run %v, want %v", dep, got, id)
		}
	}
	f.refreshDiscovery()
	if f.runs() != 2 || f.tracked["2026-12-12|100"].runID.V != id {
		t.Fatalf("duplicate run: %v runs", f.runs())
	}
}

func zipPathOf(f *gtfsFixture) string {
	return filepath.Join(f.cfg.DataDir, "gtfs", "trenord_gtfs.zip")
}

func TestFailedGtfsRefreshKeepsTimetable(t *testing.T) {
	good := testTrip{"100-new", "100", "11:30:00", "12:30:00", "20261213"}
	for name, serve := range map[string]func() (int, []byte, error){
		"network":          func() (int, []byte, error) { return 0, nil, errors.New("boom") },
		"http 503":         func() (int, []byte, error) { return 503, nil, nil },
		"not a zip":        ok([]byte("<html>maintenance</html>")),
		"truncated":        ok(feedZip(t, "Alpha", good)[:300]),
		"empty":            ok(feedZip(t, "Alpha")),
		"nothing on today": ok(feedZip(t, "Alpha", good)),
	} {
		t.Run(name, func(t *testing.T) {
			f := newGtfsFixture(t)
			cached, _ := os.ReadFile(zipPathOf(f))
			f.serve = serve
			f.refresh()
			if !gtfs.HasService(f.db, "2026-12-12") || len(f.tracked) != 2 || f.runs() != 2 {
				t.Fatalf("timetable lost: tracked %d, runs %v", len(f.tracked), f.runs())
			}
			if b, _ := os.ReadFile(zipPathOf(f)); !bytes.Equal(b, cached) {
				t.Fatal("bad feed cached")
			}
			if f.logged("refresh failed, keeping the current timetable") != 1 {
				t.Fatal("no warning")
			}
			if f.nextGtfsRefreshAt != core.NowF()+gtfsRetryMs {
				t.Fatal("no retry in an hour")
			}
			// a restart with the same bad download must not be fatal either
			// and, with a 13 h old cache, is retried in an hour, not in 11
			old := time.UnixMilli(core.Now()).Add(-13 * time.Hour)
			if err := os.Chtimes(zipPathOf(f), old, old); err != nil {
				t.Fatal(err)
			}
			if err := gtfs.EnsureScheduleLoaded(f.cfg, f.db); err != nil {
				t.Fatal(err)
			}
			f.nextGtfsRefreshAt = 0 // as in a new process
			f.db.Lock()
			f.refreshGtfs(core.NowF())
			f.db.Unlock()
			if f.nextGtfsRefreshAt != core.NowF()+gtfsRetryMs {
				t.Fatal("startup failure not retried in an hour")
			}
		})
	}
}

func TestWarnsWhenTodayIsOutsideTheFeed(t *testing.T) {
	f := newGtfsFixture(t)
	f.serve = func() (int, []byte, error) { return 503, nil, nil }
	check := func(want int) {
		t.Helper()
		f.db.Lock()
		f.refreshGtfs(core.NowF())
		f.db.Unlock()
		f.wg.Wait()
		if got := f.logged(noServiceMsg); got != want {
			t.Fatalf("%d warnings, want %d", got, want)
		}
	}
	check(0)
	setNow("2026-12-13", 12)
	check(1)
	check(1) // hourly, not every tick
	// the next feed ends the outage
	f.serve = ok(feedZip(t, "Alpha", testTrip{"100-new", "100", "13:30:00", "14:30:00", "20261213"}))
	setNow("2026-12-13", 13)
	f.refresh()
	if f.tracked["2026-12-13|100"] == nil {
		t.Fatal("no trains after the new feed")
	}
	before := f.logged(noServiceMsg)
	check(before)
}
