package collector

import (
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// poller.ts: adaptive polling scheduler (GOAL.md §36).
//
// Concurrency model. The Node collector is one event loop: everything
// between two awaits runs atomically. Here the DB mutex plays the event
// loop: every goroutine holds it while it runs collector logic and releases
// it only around network waits (c.blocking). Ordering-sensitive steps that
// TS performs synchronously before its first await (claiming a poll slot,
// queueing in the per-source HTTP gate) are done inline, under the lock, in
// the same order as the TS.

type trackedRun struct {
	runID                        core.NullF
	trainNumber, serviceDate     string
	schedDepEpoch, schedArrEpoch core.NullF
	oldDepSec                    core.NullF // departure before a timetable reload moved the run
	watch                        bool
	vtRef                        *providers.VtTrainRef
	vtRefTriedAt                 float64
	nextMiaAt, nextVtAt          float64
	lastStatus                   core.NullS // lastState?.status
	hasState                     bool
	miaPending, vtPending        bool
}

const (
	tickMs        = 5000
	discoveryMs   = 60_000
	gtfsRefreshMs = 24 * 3600_000
	gtfsRetryMs   = 3600_000
)

// Collector is poller.ts Collector.
type Collector struct {
	db        *core.DB
	cfg       core.Config
	watchlist []string

	tracked map[string]*trackedRun
	order   []string // Map insertion order

	lastDiscovery, lastSummary, lastStatsRefresh float64
	lastAtmPoll, lastAtmGtfsAt, lastMetroPollAt  float64
	lastPruneWatchesAt                           float64
	lastCalendar                                 int64
	stopped                                      bool
	ticker                                       *time.Ticker
	wg                                           sync.WaitGroup // background goroutines

	weather       weatherState
	gauge         gaugeState
	model         modelCache
	netDelay      core.NullF
	netDelayAt    int64
	netDelaySet   bool
	riskCfg       riskConfig
	riskCfgRaw    string
	riskCfgHas    bool
	riskCfgSet    bool
	riskMemory    map[float64]riskMem
	stopNames     map[string]core.NullS
	stopKnown     map[string]bool
	probesRunning bool
	atmGtfsBusy   bool
	gtfsBusy      bool

	nextGtfsRefreshAt, nextServiceCheckAt float64
}

// New is the Collector constructor.
func New(db *core.DB, cfg core.Config, watch []string) *Collector {
	return &Collector{db: db, cfg: cfg, watchlist: watch, tracked: map[string]*trackedRun{},
		riskMemory: map[float64]riskMem{}, stopNames: map[string]core.NullS{}, stopKnown: map[string]bool{}}
}

// blocking releases the event lock around a network wait.
func (c *Collector) blocking(fn func()) {
	c.db.Unlock()
	defer c.db.Lock()
	fn()
}

// spawn runs fn as a new "async task": it takes the event lock first.
func (c *Collector) spawn(fn func()) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.db.Lock()
		defer c.db.Unlock()
		defer func() {
			if r := recover(); r != nil {
				core.Error("collector: task panic", core.F("error", core.JSString(r)))
			}
		}()
		fn()
	}()
}

// spawnNoLock runs fn without the event lock (pure network work).
func (c *Collector) spawnNoLock(fn func()) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		fn()
	}()
}

// TrackedCount is trackedCount().
func (c *Collector) TrackedCount() int {
	c.db.Lock()
	defer c.db.Unlock()
	return len(c.tracked)
}

// pollIntervalMs is poller.ts pollIntervalMs (+Inf = stop polling).
func pollIntervalMs(tr *trackedRun, cfg core.Config, now float64) float64 {
	if tr.watch {
		return 25_000
	}
	grace := cfg.RunCooldownMinutes * 60_000
	if tr.schedArrEpoch.Valid && now > tr.schedArrEpoch.V+grace {
		return math.Inf(1)
	}
	if tr.lastStatus.Valid && (tr.lastStatus.V == "arrived" || tr.lastStatus.V == "cancelled") {
		return math.Inf(1)
	}
	if tr.schedDepEpoch.Valid && now < tr.schedDepEpoch.V {
		minToDep := (tr.schedDepEpoch.V - now) / 60_000
		switch {
		case minToDep > 60:
			return 300_000
		case minToDep > 30:
			return 120_000
		case minToDep > 10:
			return 60_000
		}
		return 30_000
	}
	return 30_000
}

func sourcePaused(db *core.DB, source string, now float64) bool {
	r := db.Get("SELECT paused_until, consecutive_errors FROM provider_health WHERE source=?", source)
	if r == nil {
		return false
	}
	if p := r.F("paused_until"); p.Valid && p.V > now {
		return true
	}
	return r.N("consecutive_errors") >= 5
}

func markSourcePause(db *core.DB, source string, until float64) {
	store.UpdateProviderHealth(db, source, store.HealthUpdate{OK: false, Error: core.S("consecutive failures: pausing"), BackoffUntil: core.F64(until)})
}

// Start begins the 5 s tick (setInterval semantics: ticks may overlap).
func (c *Collector) Start() {
	c.db.Lock()
	c.stopped = false
	c.ticker = time.NewTicker(tickMs * time.Millisecond)
	t := c.ticker
	c.db.Unlock()
	go func() {
		for range t.C {
			go c.tickLocked()
		}
	}()
}

// Stop stops ticking (in-flight work finishes on its own).
func (c *Collector) Stop() {
	c.db.Lock()
	c.stopped = true
	if c.ticker != nil {
		c.ticker.Stop()
	}
	c.db.Unlock()
}

// RunOnce is runOnce().
func (c *Collector) RunOnce() { c.tickLocked() }

func (c *Collector) tickLocked() {
	c.db.Lock()
	defer c.db.Unlock()
	c.tick()
}

func (c *Collector) key(serviceDate, num string) string { return serviceDate + "|" + num }

func (c *Collector) setTracked(k string, tr *trackedRun) {
	if _, ok := c.tracked[k]; !ok {
		c.order = append(c.order, k)
	}
	c.tracked[k] = tr
}

func (c *Collector) deleteTracked(k string) {
	if _, ok := c.tracked[k]; !ok {
		return
	}
	delete(c.tracked, k)
	for i, x := range c.order {
		if x == k {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

func (c *Collector) tick() {
	if c.stopped {
		return
	}
	now := core.NowF()
	err := core.Catch(func() {
		if now-c.lastDiscovery > discoveryMs || len(c.tracked) == 0 {
			c.lastDiscovery = now
			c.refreshDiscovery()
		}
		c.pollDue(now)
		c.maintenance(now)
		c.prune(now)
		if now-c.lastSummary > 60_000 {
			c.lastSummary = now
			withState, running := 0.0, 0.0
			mia, vt := 0.0, 0.0
			for _, k := range c.order {
				tr := c.tracked[k]
				if tr.hasState {
					withState++
					if tr.lastStatus.Valid && tr.lastStatus.V == "running" {
						running++
					}
				}
				if tr.miaPending {
					mia++
				}
				if tr.vtPending {
					vt++
				}
			}
			core.Info("collector: summary", core.F("tracked", float64(len(c.tracked))), core.F("withState", withState),
				core.F("running", running), core.F("pending", core.Obj{{K: "mia", V: mia}, {K: "vt", V: vt}}),
				core.F("gateQueue", providers.GateQueueDepth()))
		}
	})
	if err != nil {
		core.Error("collector: tick failed", core.F("error", core.ErrStr(err)))
	}
}

func (c *Collector) refreshDiscovery() {
	var found []discoveredRun
	// one transaction for the whole pass (TS: two autocommits per run)
	c.db.Tx(func() {
		found = discoverRuns(c.db, c.cfg.MaxTrackedRuns, 90, c.cfg.RunCooldownMinutes, core.NowF(), func(k string, oldDepSec float64) {
			if tr := c.tracked[k]; tr != nil {
				tr.oldDepSec = core.F64(oldDepSec)
			}
		})
	})
	for _, d := range found {
		k := c.key(d.serviceDate, d.trainNumber)
		if cur, ok := c.tracked[k]; ok {
			cur.runID = core.F64(d.runID)
			cur.schedDepEpoch = d.schedDepEpoch
			cur.schedArrEpoch = d.schedArrEpoch
		} else {
			c.setTracked(k, &trackedRun{runID: core.F64(d.runID), trainNumber: d.trainNumber, serviceDate: d.serviceDate,
				schedDepEpoch: d.schedDepEpoch, schedArrEpoch: d.schedArrEpoch})
		}
	}
	for _, num := range c.watchlist {
		today := core.RomeYmd(core.Now())
		k := c.key(today, num)
		if _, ok := c.tracked[k]; !ok {
			c.setTracked(k, &trackedRun{trainNumber: num, serviceDate: core.RomeYmd(core.Now()), watch: true})
		}
	}
}

// refreshGtfs reloads the timetable a day after the last download (an hour
// after a failed attempt) and warns while it has no trains for today.
func (c *Collector) refreshGtfs(now float64) {
	if now >= c.nextServiceCheckAt {
		c.nextServiceCheckAt = now + gtfsRetryMs
		if today := core.RomeYmd(int64(now)); !gtfs.HasService(c.db, today) {
			core.Warn("gtfs: timetable has no train service for today", core.F("date", today))
		}
	}
	if c.nextGtfsRefreshAt == 0 {
		c.nextGtfsRefreshAt = gtfs.ZipTime(c.cfg) + gtfsRefreshMs
		if gtfs.ZipStale(c.cfg) { // the startup attempt failed
			c.nextGtfsRefreshAt = now + gtfsRetryMs
		}
	}
	if now < c.nextGtfsRefreshAt || c.gtfsBusy {
		return
	}
	c.gtfsBusy = true
	c.nextGtfsRefreshAt = now + gtfsRetryMs
	c.spawn(func() {
		defer func() { c.gtfsBusy = false }()
		var zip []byte
		var err error
		c.blocking(func() { zip, err = gtfs.DownloadZip(c.cfg) })
		if c.stopped {
			return
		}
		if err == nil {
			err = gtfs.InstallZip(c.cfg, c.db, zip)
		}
		if err != nil {
			core.Warn("gtfs: refresh failed, keeping the current timetable", core.F("error", core.ErrStr(err)))
			return
		}
		c.nextGtfsRefreshAt = core.NowF() + gtfsRefreshMs
		c.nextServiceCheckAt = 0
		clear(c.stopNames)
		clear(c.stopKnown)
		// still under the lock: rebind live runs before any poll result lands
		c.refreshDiscovery()
	})
}

// maintenance is poller.ts maintenance.
func (c *Collector) maintenance(now float64) {
	c.refreshWeather()
	c.refreshGauges()
	c.refreshCalendar()
	c.refreshGtfs(now)
	if err := core.Catch(c.runDueProbes); err != nil {
		core.Warn("collector: probes failed", core.F("error", core.ErrStr(err)))
	}
	if now-c.lastPruneWatchesAt > 24*3600_000 {
		c.lastPruneWatchesAt = now
		pruneWatches(c.db)
	}
	atmStops := providers.AtmConfiguredStops()
	if len(atmStops) > 0 && now-c.lastAtmGtfsAt > 24*3600_000 {
		c.lastAtmGtfsAt = now
		if !c.atmGtfsBusy {
			c.atmGtfsBusy = true
			ua, dataDir := c.cfg.UserAgent, c.cfg.DataDir
			c.spawnNoLock(func() {
				defer func() { c.db.Lock(); c.atmGtfsBusy = false; c.db.Unlock() }()
				gtfs.EnsureAtmSchedule(dataDir, c.db, func() []byte { return providers.FetchAtmGtfsZip(ua) }, filepath.Join(dataDir, "gtfs", "atm_gtfs.zip"))
			})
		}
	}
	if now-c.lastMetroPollAt > 6*3600_000 {
		c.lastMetroPollAt = now
		w := providers.Enqueue(providers.AtmSource, providers.SourceSpacing(providers.AtmSource))
		c.spawn(func() {
			err := core.Catch(func() {
				var lines []providers.MetroLineStatus
				c.blocking(func() { lines = providers.FetchMetroStatusAfter(w, c.cfg.UserAgent) })
				for _, l := range lines {
					if !l.Disrupted {
						continue
					}
					title := "Metro " + l.Line
					if l.Direction.Valid {
						title += " — " + l.Direction.V
					}
					store.InsertServiceAlert(c.db, store.AlertArgs{Source: "atm-sm", Title: core.S(title), Description: l.Status, Severity: core.S("WARNING"), Raw: l.JSON()})
				}
			})
			if err != nil {
				core.Warn("collector: metro status poll failed", core.F("error", core.ErrStr(err)))
			}
		})
	}
	if now-c.lastStatsRefresh > 10*60_000 {
		c.lastStatsRefresh = now
		err := core.Catch(func() {
			n := store.RefreshSegmentStats(c.db)
			store.LogSegmentSummary(c.db)
			core.Info("collector: segment stats refreshed", core.F("segmentsSeen", float64(n)))
		})
		if err != nil {
			core.Warn("collector: segment stats refresh failed", core.F("error", core.ErrStr(err)))
		}
	}
	if len(atmStops) > 0 && now-c.lastAtmPoll > 60_000 {
		c.lastAtmPoll = now
		for _, stopID := range atmStops {
			stopID := stopID
			fetchedAt := core.NowF()
			w := providers.Enqueue(providers.AtmSource, providers.SourceSpacing(providers.AtmSource))
			c.spawn(func() { c.pollAtmStop(stopID, fetchedAt, w) })
		}
	}
}

func (c *Collector) pollAtmStop(stopID string, fetchedAt float64, w *providers.Waiter) {
	err := core.Catch(func() {
		var snap providers.AtmStopSnapshot
		c.blocking(func() { snap = providers.FetchAtmStopAfter(w, stopID, c.cfg.UserAgent) })
		c.db.Tx(func() {
			store.PutSnapshot(c.db, c.cfg.DataDir, store.PutSnapshotArgs{
				Source: providers.AtmSource, EntityKey: "stop|" + stopID, FetchedAt: fetchedAt,
				HTTPStatus: snap.Result.Status, Etag: snap.Result.Etag, LastModified: snap.Result.LastModified,
				PayloadJSON: snap.Raw, ParserVersion: "atm-v1", Error: errIfNotOK(snap.Result),
			})
			store.UpdateProviderHealth(c.db, providers.AtmSource, store.HealthUpdate{OK: snap.Result.OK, LatencyMs: core.F64(snap.Result.LatencyMs), Error: snap.Result.Error})
			if snap.Result.OK {
				wm := make([]any, len(snap.WaitMessages))
				dec := make([]any, len(snap.WaitMessages))
				var flags []string
				seen := map[string]bool{}
				for i, m := range snap.WaitMessages {
					wm[i] = core.Obj{{K: "line", V: m.Line}, {K: "message", V: m.Message}}
					eta, flag := providers.DecodeWaitMessage(m.Message)
					dec[i] = core.Obj{{K: "line", V: m.Line}, {K: "message", V: m.Message}, {K: "etaSec", V: eta}, {K: "flag", V: flag}}
					if flag.Valid && !seen[flag.V] {
						seen[flag.V] = true
						flags = append(flags, flag.V)
					}
				}
				var qf core.NullS
				if len(flags) > 0 {
					qf = core.S(core.Stringify(flags))
				}
				c.db.Run("INSERT INTO atm_stop_observations(stop_id, fetched_at, wait_messages, raw_hash, etas_json, quality_flags) VALUES(?,?,?,?,?,?)",
					stopID, fetchedAt, core.Stringify(wm), core.FormatNumber(float64(core.UTF16Len(snap.Raw))), core.Stringify(dec), qf)
			}
		})
	})
	if err != nil {
		core.Warn("collector: atm poll error", core.F("stopId", stopID), core.F("error", core.ErrStr(err)))
	}
}

func errIfNotOK(r providers.FetchResult) core.NullS {
	if r.OK {
		return core.NullS{}
	}
	return r.Error
}

// pollDue is poller.ts pollDue: claim every due run in Map order, then wait.
func (c *Collector) pollDue(now float64) {
	var due []*trackedRun
	for _, k := range c.order {
		tr := c.tracked[k]
		iv := pollIntervalMs(tr, c.cfg, now)
		if math.IsInf(iv, 1) {
			continue
		}
		if tr.nextMiaAt <= now || tr.nextVtAt <= now {
			due = append(due, tr)
		}
	}
	var wg sync.WaitGroup
	for _, tr := range due {
		c.pollRun(tr, now, &wg)
	}
	c.blocking(wg.Wait)
}

func (c *Collector) pollRun(tr *trackedRun, now float64, wg *sync.WaitGroup) {
	wantMia := tr.nextMiaAt <= now && !tr.miaPending && !sourcePaused(c.db, providers.MiaSource, now)
	wantVt := tr.nextVtAt <= now && !tr.vtPending && !sourcePaused(c.db, providers.VtSource, now)
	floor := c.cfg.MinPollSeconds * 1000
	if wantMia {
		tr.nextMiaAt = now + math.Max(pollIntervalMs(tr, c.cfg, now), floor)
		tr.miaPending = true
		fetchedAt := core.NowF()
		w := providers.Enqueue(providers.MiaSource, providers.SourceSpacing(providers.MiaSource))
		wg.Add(1)
		c.spawn(func() {
			defer wg.Done()
			defer func() { tr.miaPending = false }()
			c.pollMia(tr, fetchedAt, w)
		})
	}
	if wantVt {
		tr.nextVtAt = now + math.Max(pollIntervalMs(tr, c.cfg, now), floor)
		tr.vtPending = true
		// synchronous prefix of pollVt: ref back-off check + gate enqueue
		var w *providers.Waiter
		skip := false
		var fetchedAt float64
		if tr.vtRef == nil {
			if core.NowF()-tr.vtRefTriedAt < 10*60_000 {
				skip = true
			} else {
				tr.vtRefTriedAt = core.NowF()
				w = providers.Enqueue(providers.VtSource, providers.SourceSpacing(providers.VtSource))
			}
		} else {
			fetchedAt = core.NowF()
			w = providers.Enqueue(providers.VtSource, providers.SourceSpacing(providers.VtSource))
		}
		if skip {
			tr.vtPending = false
		} else {
			wg.Add(1)
			c.spawn(func() {
				defer wg.Done()
				defer func() { tr.vtPending = false }()
				c.pollVt(tr, w, fetchedAt)
			})
		}
	}
}

func isEntityMiss(status float64) bool { return status == 400 || status == 404 }

func (c *Collector) pollMia(tr *trackedRun, fetchedAt float64, w *providers.Waiter) {
	var f providers.MiaFetch
	var perr error
	c.blocking(func() { f, perr = providers.FetchMiaTrainAfter(w, tr.trainNumber, c.cfg.UserAgent) })
	c.afterMiaFetch(tr, &f, perr, fetchedAt, true)
}

// afterMiaFetch is the part of pollMia after `await fetchMia`: one
// transaction for the whole result, the catch → provider_health error.
func (c *Collector) afterMiaFetch(tr *trackedRun, f *providers.MiaFetch, perr error, fetchedAt float64, logIt bool) {
	err := perr
	if err == nil {
		err = core.Catch(func() { c.db.Tx(func() { c.storeMia(tr, f, fetchedAt) }) })
	}
	if err != nil {
		store.UpdateProviderHealth(c.db, providers.MiaSource, store.HealthUpdate{OK: false, Error: core.S(core.ErrStr(err))})
		core.Warn("collector: mia poll error", core.F("train", tr.trainNumber), core.F("error", core.ErrStr(err)))
	}
}

func (c *Collector) storeMia(tr *trackedRun, f *providers.MiaFetch, fetchedAt float64) {
	var rel core.NullS
	if f.RelevantHash != "" {
		rel = core.S(f.RelevantHash)
	}
	snap := store.PutSnapshot(c.db, c.cfg.DataDir, store.PutSnapshotArgs{
		Source: providers.MiaSource, EntityKey: "train|" + tr.trainNumber, FetchedAt: fetchedAt,
		HTTPStatus: f.Result.Status, Etag: f.Result.Etag, LastModified: f.Result.LastModified,
		PayloadJSON: f.Raw, RelevantHash: rel, ParserVersion: providers.MiaParserVersion, Error: errIfNotOK(f.Result),
	})
	miss := isEntityMiss(f.Result.Status)
	herr := f.Result.Error
	if miss {
		herr = core.NullS{}
	}
	store.UpdateProviderHealth(c.db, providers.MiaSource, store.HealthUpdate{OK: f.Result.OK || miss, LatencyMs: core.F64(f.Result.LatencyMs), Error: herr, Changed: snap.Changed})
	if !f.Result.OK {
		if miss {
			core.Info("collector: mia entity miss", core.F("train", tr.trainNumber), core.F("status", f.Result.Status))
		}
		return
	}
	if f.Snapshot == nil {
		return
	}
	runID, sd, num := c.ingestSnapshot(f.Snapshot, fetchedAt, snap)
	if !tr.runID.Valid || runID != tr.runID.V {
		if cur, ok := c.tracked[c.key(sd, num)]; ok {
			cur.runID = core.F64(runID)
		} else if tr.watch && sd == tr.serviceDate {
			tr.runID = core.F64(runID)
		}
	}
	if snap.Changed {
		c.ingestState(tr, core.F64(runID))
	} else if tr.runID.Valid {
		c.reloadStateQuietly(tr)
	}
	if f.Result.Status == 403 || f.Result.Status == 429 {
		markSourcePause(c.db, providers.MiaSource, core.NowF()+10*60_000)
	}
}

func (c *Collector) vtAutocompleteLocked(num string) ([]providers.VtTrainRef, providers.FetchResult) {
	w := providers.Enqueue(providers.VtSource, providers.SourceSpacing(providers.VtSource))
	var refs []providers.VtTrainRef
	var res providers.FetchResult
	c.blocking(func() { refs, res = providers.VtAutocompleteAfter(w, num, c.cfg.UserAgent) })
	return refs, res
}

func (c *Collector) fetchVtLocked(ref providers.VtTrainRef, w *providers.Waiter) (providers.VtFetch, error) {
	if w == nil {
		w = providers.Enqueue(providers.VtSource, providers.SourceSpacing(providers.VtSource))
	}
	var f providers.VtFetch
	var err error
	c.blocking(func() { f, err = providers.FetchVtTrainAfter(w, ref, c.cfg.UserAgent) })
	return f, err
}

func (c *Collector) pollVt(tr *trackedRun, w *providers.Waiter, fetchedAt float64) {
	err := core.Catch(func() {
		if tr.vtRef == nil {
			var refs []providers.VtTrainRef
			var res providers.FetchResult
			c.blocking(func() { refs, res = providers.VtAutocompleteAfter(w, tr.trainNumber, c.cfg.UserAgent) })
			miss := isEntityMiss(res.Status)
			herr := res.Error
			if miss {
				herr = core.NullS{}
			}
			store.UpdateProviderHealth(c.db, providers.VtSource, store.HealthUpdate{OK: res.OK || miss, LatencyMs: core.F64(res.LatencyMs), Error: herr})
			if !res.OK {
				return
			}
			var ref *providers.VtTrainRef
			for i := range refs {
				if c.vtRefMatches(refs[i], tr) {
					ref = &refs[i]
					break
				}
			}
			if ref == nil {
				return
			}
			tr.vtRef = ref
			core.Info("collector: vt ref resolved", core.F("train", tr.trainNumber), core.F("ref", ref.OriginCode), core.F("dep", core.ISO(ref.DepartureEpochMs)))
			fetchedAt = core.NowF()
			w = providers.Enqueue(providers.VtSource, providers.SourceSpacing(providers.VtSource))
		}
		ref := *tr.vtRef
		f, perr := c.fetchVtLocked(ref, w)
		c.afterVtFetch(tr, ref, &f, perr, fetchedAt, true)
	})
	if err != nil {
		store.UpdateProviderHealth(c.db, providers.VtSource, store.HealthUpdate{OK: false, Error: core.S(core.ErrStr(err))})
		core.Warn("collector: vt poll error", core.F("train", tr.trainNumber), core.F("error", core.ErrStr(err)))
	}
}

// afterVtFetch is the part of pollVt after `await fetchVtTrain`.
func (c *Collector) afterVtFetch(tr *trackedRun, ref providers.VtTrainRef, f *providers.VtFetch, perr error, fetchedAt float64, logIt bool) {
	err := perr
	if err == nil {
		err = core.Catch(func() { c.db.Tx(func() { c.storeVt(tr, ref, f, fetchedAt) }) })
	}
	if err != nil {
		store.UpdateProviderHealth(c.db, providers.VtSource, store.HealthUpdate{OK: false, Error: core.S(core.ErrStr(err))})
		core.Warn("collector: vt poll error", core.F("train", tr.trainNumber), core.F("error", core.ErrStr(err)))
	}
}

func (c *Collector) storeVt(tr *trackedRun, ref providers.VtTrainRef, f *providers.VtFetch, fetchedAt float64) {
	var rel core.NullS
	if f.RelevantHash != "" {
		rel = core.S(f.RelevantHash)
	}
	snap := store.PutSnapshot(c.db, c.cfg.DataDir, store.PutSnapshotArgs{
		Source: providers.VtSource, EntityKey: ref.TrainNumber + "|" + ref.OriginCode + "|" + core.FormatNumber(ref.DepartureEpochMs),
		FetchedAt: fetchedAt, HTTPStatus: f.Result.Status, Etag: f.Result.Etag, LastModified: f.Result.LastModified,
		PayloadJSON: f.Raw, RelevantHash: rel, ParserVersion: providers.VtParserVersion, Error: errIfNotOK(f.Result),
	})
	miss := isEntityMiss(f.Result.Status)
	herr := f.Result.Error
	if miss {
		herr = core.NullS{}
	}
	store.UpdateProviderHealth(c.db, providers.VtSource, store.HealthUpdate{OK: f.Result.OK || miss, LatencyMs: core.F64(f.Result.LatencyMs), Error: herr, Changed: snap.Changed})
	if !f.Result.OK || f.Snapshot == nil {
		return
	}
	runID, _, _ := c.ingestSnapshot(f.Snapshot, fetchedAt, snap)
	if snap.Changed {
		c.ingestState(tr, core.F64(runID))
	}
}

func (c *Collector) vtRefMatches(r providers.VtTrainRef, tr *trackedRun) bool {
	if core.RomeYmd(int64(r.DepartureEpochMs)) != tr.serviceDate {
		return false
	}
	if !tr.schedDepEpoch.Valid {
		return true
	}
	return math.Abs(r.DepartureEpochMs-tr.schedDepEpoch.V) <= 26*3600_000
}

// loadFusedStatus reads status back from train_state.state_json.
func (c *Collector) loadFusedStatus(runID float64) (core.NullS, *fusedSummary, bool) {
	r := c.db.Get("SELECT state_json FROM train_state WHERE run_id=?", runID)
	if r == nil {
		return core.NullS{}, nil, false
	}
	j, err := core.ParseJSON(r.S("state_json").V)
	if err != nil {
		return core.NullS{}, nil, false
	}
	o, _ := j.(core.Obj)
	sum := &fusedSummary{}
	var status core.NullS
	if o != nil {
		if v, ok := o.Get("status"); ok {
			if s, ok := v.(string); ok {
				status = core.S(s)
			}
		}
		sum.raw = o
	}
	return status, sum, true
}

type fusedSummary struct{ raw core.Obj }

func (c *Collector) ingestState(tr *trackedRun, runID core.NullF) {
	if !runID.Valid {
		return
	}
	status, sum, ok := c.loadFusedStatus(runID.V)
	if !ok {
		return
	}
	tr.lastStatus, tr.hasState = status, true
	tr.runID = runID
	core.Info("collector: state", core.F("line", summaryLineFromState(sum.raw)), core.F("src", objGet(sum.raw, "latestSource")))
}

func (c *Collector) reloadStateQuietly(tr *trackedRun) {
	if !tr.runID.Valid {
		return
	}
	if status, _, ok := c.loadFusedStatus(tr.runID.V); ok {
		tr.lastStatus, tr.hasState = status, true
	}
}

func objGet(o core.Obj, k string) any {
	if o == nil {
		return nil
	}
	if v, ok := o.Get(k); ok {
		return v
	}
	return core.Undefined
}

// summaryLineFromState is stateSummaryLine over the persisted JSON.
func summaryLineFromState(o core.Obj) string {
	num := func(k string) core.NullF {
		if v, ok := objGet(o, k).(float64); ok {
			return core.F64(v)
		}
		return core.NullF{}
	}
	str := func(k string) string { return core.JSString(objGet(o, k)) }
	st := &fusedState{trainNumber: str("trainNumber"), serviceDate: str("serviceDate"), status: str("status"), confidence: str("confidence"),
		schedDepEpoch: num("schedDepEpoch"), operatorDelaySec: num("operatorDelaySec")}
	return stateSummaryLine(st)
}

// prune is poller.ts prune.
func (c *Collector) prune(now float64) {
	grace := c.cfg.RunCooldownMinutes*60_000 + 5*60_000
	for _, k := range append([]string(nil), c.order...) {
		tr := c.tracked[k]
		if tr == nil || tr.watch {
			continue
		}
		if !math.IsInf(pollIntervalMs(tr, c.cfg, now), 1) {
			continue
		}
		finished := tr.hasState && tr.lastStatus.Valid && (tr.lastStatus.V == "arrived" || tr.lastStatus.V == "cancelled")
		expired := tr.schedArrEpoch.Valid && now >= tr.schedArrEpoch.V+grace
		if finished || expired {
			c.deleteTracked(k)
			core.Info("collector: untracked", core.F("train", tr.trainNumber), core.F("date", tr.serviceDate))
		}
	}
}

// Shutdown waits for in-flight synchronous sections, flushes the ClickHouse
// mirror and closes the DB.
func (c *Collector) Shutdown() {
	c.Stop()
	store.CH.Close()
	c.db.Lock()
	_ = c.db.Close()
}

var _ = strings.TrimSpace
