package collector

import (
	"regexp"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// probes.ts (F8): weekly national-rail sample, monthly RAPSODIA catalog scan.

func lastProbeAt(db *core.DB, kind string) float64 {
	r := db.Get("SELECT MAX(created_at) AS t FROM probe_results WHERE kind=?", kind)
	if r == nil {
		return 0
	}
	return r.F("t").Or(0)
}

func recordProbe(db *core.DB, kind string, payload core.Obj) {
	db.Run("INSERT INTO probe_results(kind, payload_json, created_at) VALUES(?,?,?)", kind, core.Stringify(payload), core.NowF())
	old := db.Query("SELECT kind, created_at FROM probe_results ORDER BY created_at DESC LIMIT -1 OFFSET 20")
	for _, r := range old {
		db.Run("DELETE FROM probe_results WHERE kind=? AND created_at=?", r.V("kind"), r.V("created_at"))
	}
}

var nationalSample = []float64{9505, 9610, 8710, 522, 657, 713, 350, 19636, 2206, 2914}

func (c *Collector) probeNationalRail() {
	usable := 0.0
	for _, num := range nationalSample {
		_ = core.Catch(func() {
			refs, _ := c.vtAutocompleteLocked(core.FormatNumber(num))
			if len(refs) == 0 {
				return
			}
			t, err := c.fetchVtLocked(refs[0], nil)
			if err == nil && t.Result.OK && t.Snapshot != nil && len(t.Snapshot.Stops) >= 2 {
				usable++
			}
		})
	}
	payload := core.Obj{{K: "sampled", V: float64(len(nationalSample))}, {K: "usable", V: usable},
		{K: "usablePct", V: core.JSRound(usable / float64(len(nationalSample)) * 100)},
		{K: "note", V: "flip discovery nationwide when usablePct > 50 (decision, then §42 volume check)"}}
	recordProbe(c.db, "national-rail", payload)
	core.Info("probe: national rail", payload...)
}

var gtfsRtRe = regexp.MustCompile(`(?i)gtfs.*(real.?time|rt)|(real.?time|rt).*gtfs`)

func (c *Collector) probeRapsodia() {
	hits := []any{}
	res, err := jsFetch(c, "https://www.dati.lombardia.it/api/catalog/v1?q="+core.EncodeURIComponent("gtfs realtime")+"&limit=20",
		map[string]string{"accept": "application/json", "user-agent": c.cfg.UserAgent}, 0)
	if err != nil {
		core.Warn("probe: rapsodia catalog unreachable", core.F("error", "TypeError: fetch failed"))
	} else if res.ok {
		if data, perr := core.ParseJSON(res.body); perr == nil {
			results, _ := getArr(data, "results")
			for _, r := range results {
				resource, _ := getObj(r, "resource")
				nameV, _ := getObj(resource, "name")
				name := ""
				if nameV != nil {
					name = core.JSString(nameV)
				}
				if gtfsRtRe.MatchString(name) {
					idV, _ := getObj(resource, "id")
					id := ""
					if idV != nil {
						id = core.JSString(idV)
					}
					hits = append(hits, name+"#"+id)
				}
			}
		}
	}
	found := len(hits) > 0
	note := "placeholder stays"
	if found {
		note = "RAPSODIA FEED APPEARED — wire providers/rapsodia.ts (TRENO_RAPSODIA_URL + protobuf decode)"
	}
	recordProbe(c.db, "rapsodia-catalog", core.Obj{{K: "gtfsRealtimeDatasets", V: hits}, {K: "found", V: found}, {K: "note", V: note}})
	core.Info("probe: rapsodia catalog", core.F("found", found))
}

// runDueProbes is probes.ts runDueProbes (self-gated; one run at a time).
func (c *Collector) runDueProbes() {
	if c.probesRunning {
		// The TS starts a new runDueProbes every tick; the gate is the
		// probe_results timestamp written at the end, so concurrent runs
		// during a long probe repeat it. One in flight is the intent.
		return
	}
	store.EnsureProbeTable(c.db)
	now := core.NowF()
	needNational := now-lastProbeAt(c.db, "national-rail") > 7*86400_000
	needRapsodia := now-lastProbeAt(c.db, "rapsodia-catalog") > 30*86400_000
	if !needNational && !needRapsodia {
		return
	}
	c.probesRunning = true
	c.spawn(func() {
		defer func() { c.probesRunning = false }()
		if needNational {
			if err := core.Catch(c.probeNationalRail); err != nil {
				core.Warn("probe: national failed", core.F("error", core.ErrStr(err)))
			}
		}
		if now-lastProbeAt(c.db, "rapsodia-catalog") > 30*86400_000 {
			if err := core.Catch(c.probeRapsodia); err != nil {
				core.Warn("probe: rapsodia failed", core.F("error", core.ErrStr(err)))
			}
		}
	})
}

var _ = providers.VtSource
