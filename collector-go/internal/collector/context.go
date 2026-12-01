package collector

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// ---------------------------------------------------------------- weather.ts

var weatherPoints = []struct {
	lat, lon string
}{{"45.46", "9.19"}, {"45.54", "10.21"}, {"45.82", "8.82"}}

type weatherState struct {
	at       int64
	precip   core.NullF
	source   core.NullS
	inflight bool
	lastTry  int64
	failures int
}

const (
	weatherTTL        = 30 * 60_000
	weatherMaxBackoff = 6 * 3600_000
)

func (w *weatherState) nextDelay() int64 {
	if w.failures == 0 {
		return weatherTTL
	}
	d := int64(weatherTTL) << (w.failures - 1)
	if w.failures > 20 || d > weatherMaxBackoff {
		d = weatherMaxBackoff
	}
	return d
}

func (c *Collector) precipSource() core.NullS {
	if core.Now()-c.weather.at < 3*3600_000 {
		return c.weather.source
	}
	return core.NullS{}
}

func (c *Collector) currentPrecipMm() core.NullF {
	if core.Now()-c.weather.at < 3*3600_000 {
		return c.weather.precip
	}
	return core.NullF{}
}

// refreshWeather: synchronous gate inline, network in a goroutine.
func (c *Collector) refreshWeather() {
	w := &c.weather
	now := core.Now()
	if w.inflight || now-w.lastTry < w.nextDelay() {
		return
	}
	w.inflight = true
	w.lastTry = now
	c.spawn(func() {
		defer func() { w.inflight = false }()
		c.doRefreshWeather()
	})
}

func (c *Collector) doRefreshWeather() {
	w := &c.weather
	var vals []float64
	statuses := []any{}
	for _, p := range weatherPoints {
		url := "https://api.open-meteo.com/v1/forecast?latitude=" + p.lat + "&longitude=" + p.lon + "&hourly=precipitation&models=icon_seamless&forecast_days=1"
		res, err := jsFetch(c, url, nil, 8000)
		if err != nil {
			w.failures++
			core.Warn("weather refresh failed", core.F("error", jsFetchErr(err)), core.F("failures", float64(w.failures)), core.F("retryInMin", core.JSRound(float64(w.nextDelay())/60_000)))
			return
		}
		if !res.ok {
			statuses = append(statuses, res.status)
			continue
		}
		j, perr := core.ParseJSON(res.body)
		if perr != nil {
			w.failures++
			core.Warn("weather refresh failed", core.F("error", "SyntaxError: "+perr.Error()), core.F("failures", float64(w.failures)), core.F("retryInMin", core.JSRound(float64(w.nextDelay())/60_000)))
			return
		}
		hourly, _ := getObj(j, "hourly")
		times, _ := getArr(hourly, "time")
		precip, _ := getArr(hourly, "precipitation")
		prefix := core.ISO(core.NowF())[:13]
		idx := -1
		for i, t := range times {
			if s, ok := t.(string); ok && strings.HasPrefix(s, prefix) {
				idx = i
				break
			}
		}
		if idx >= 0 && idx < len(precip) && precip[idx] != nil {
			vals = append(vals, core.ToNumber(precip[idx]))
		}
	}
	if len(vals) > 0 {
		sum := 0.0
		for _, v := range vals {
			sum += v
		}
		w.at = core.Now()
		w.precip = core.F64(core.JSRound(sum/float64(len(vals))*100) / 100)
		w.source = core.S("dwd-icon")
		w.failures = 0
		core.Info("weather refreshed", core.F("precipMm", w.precip), core.F("points", float64(len(vals))))
	} else {
		w.failures++
		core.Warn("weather refresh failed", core.F("statuses", statuses), core.F("failures", float64(w.failures)), core.F("retryInMin", core.JSRound(float64(w.nextDelay())/60_000)))
	}
}

func jsFetchErr(err error) string {
	if strings.Contains(err.Error(), "deadline exceeded") {
		return "TimeoutError: The operation was aborted due to timeout"
	}
	return "TypeError: fetch failed"
}

func getObj(v any, k string) (any, bool) {
	o, ok := v.(core.Obj)
	if !ok {
		return nil, false
	}
	return o.Get(k)
}

func getArr(v any, k string) ([]any, bool) {
	x, ok := getObj(v, k)
	if !ok {
		return nil, false
	}
	a, ok := x.([]any)
	return a, ok
}

// ---------------------------------------------------------------- weather-arpa.ts

type gaugeState struct {
	at         int64
	mm         core.NullF
	warned     bool
	inflight   bool
	lastTry    int64
	sensorAt   int64
	sensorIDs  []string
	httpErrors []float64
}

func (c *Collector) gaugePrecipMm() core.NullF {
	if core.Now()-c.gauge.at < 3600_000 {
		return c.gauge.mm
	}
	return core.NullF{}
}

func (c *Collector) arpaGet(url string) any {
	res, err := jsFetch(c, url, map[string]string{"Accept": "application/json"}, 8000)
	if err != nil {
		return nil
	}
	if !res.ok {
		c.gauge.httpErrors = append(c.gauge.httpErrors, res.status)
		return nil
	}
	j, perr := core.ParseJSON(res.body)
	if perr != nil {
		return nil
	}
	return j
}

func (c *Collector) refreshGauges() {
	g := &c.gauge
	now := core.Now()
	if g.inflight || now-g.lastTry < 10*60_000 {
		return
	}
	g.inflight = true
	g.lastTry = now
	c.spawn(func() {
		defer func() { g.inflight = false }()
		c.doRefreshGauges(now)
	})
}

var arpaNear = []string{
	"within_circle(location,45.46,9.19,15000)", "within_circle(location,45.58,9.27,15000)",
	"within_circle(location,45.54,10.21,15000)", "within_circle(location,45.82,8.82,15000)",
}

func (c *Collector) nearbySensors(now int64) []string {
	g := &c.gauge
	if len(g.sensorIDs) > 0 && now-g.sensorAt < 24*3600_000 {
		return g.sensorIDs
	}
	where := strings.Join(arpaNear, " OR ")
	st := c.arpaGet("https://www.dati.lombardia.it/resource/my9y-8ykb.json?$where=" + core.EncodeURIComponent(where) + "&$limit=200")
	var ids []string
	if arr, ok := st.([]any); ok {
		for _, s := range arr {
			tip, _ := getObj(s, "tipologia")
			ts, _ := tip.(string)
			if !strings.Contains(strings.ToLower(ts), "precip") {
				continue
			}
			id, _ := getObj(s, "idsensore")
			if core.Truthy(id) {
				ids = append(ids, core.JSString(id))
			}
		}
	}
	if len(ids) > 12 {
		ids = ids[:12]
	}
	if len(ids) > 0 {
		g.sensorAt, g.sensorIDs = now, ids
	}
	return ids
}

func (c *Collector) doRefreshGauges(now int64) {
	g := &c.gauge
	g.httpErrors = nil
	sensors := c.nearbySensors(now)
	if len(sensors) == 0 {
		if !g.warned {
			core.Warn("arpa: no precipitation sensors found (dataset ids may have moved)")
			g.warned = true
		}
		g.at, g.mm = core.Now(), core.NullF{}
		return
	}
	var vals []float64
	for _, id := range sensors {
		rows := c.arpaGet("https://www.dati.lombardia.it/resource/i95f-5avh.json?idsensore=" + id + "&$order=data%20DESC&$limit=2")
		arr, _ := rows.([]any)
		if len(arr) > 0 {
			v, ok := getObj(arr[0], "valore")
			if ok && v != nil {
				n := core.ToNumber(v)
				if core.Finite(n) && n >= 0 {
					vals = append(vals, n)
				}
			}
		}
	}
	g.at = core.Now()
	if len(vals) > 0 {
		s := 0.0
		for _, v := range vals {
			s += v
		}
		g.mm = core.F64(core.JSRound(s/float64(len(vals))*100) / 100)
	} else {
		g.mm = core.NullF{}
	}
	if len(g.httpErrors) > 0 {
		seen := map[float64]bool{}
		uniq := []any{}
		for _, s := range g.httpErrors {
			if !seen[s] {
				seen[s] = true
				uniq = append(uniq, s)
			}
		}
		core.Warn("arpa: some requests failed", core.F("statuses", uniq), core.F("failed", float64(len(g.httpErrors))))
	}
	core.Info("arpa gauges refreshed", core.F("mm", g.mm), core.F("sensors", float64(len(vals))))
}

// ---------------------------------------------------------------- events.ts

const espnUA = "treno-collector/1.0 (+github.com/berry-13/treno; transit research, one fetch per day)"

var sanSiroStations = []string{"S01645", "S01066", "S01642", "S01700", "S01609"}

func upsertCalendar(db *core.DB, source, extID, kind string, title core.NullS, start, end float64, scope string, stations core.NullS) {
	db.Run(`INSERT INTO calendar_events(source, external_id, kind, title, start_epoch, end_epoch, scope, stations_csv, created_at)
     VALUES(?,?,?,?,?,?,?,?,?)
     ON CONFLICT(source, external_id) DO UPDATE SET title=excluded.title, start_epoch=excluded.start_epoch, end_epoch=excluded.end_epoch, scope=excluded.scope, stations_csv=excluded.stations_csv`,
		source, extID, kind, title, start, end, scope, stations, core.NowF())
}

func (c *Collector) refreshCalendar() {
	if core.Now()-c.lastCalendar < 24*3600_000 {
		return
	}
	c.lastCalendar = core.Now()
	c.spawn(func() {
		err := core.Catch(func() {
			importHolidays(c.db)
			c.importStadiumFixtures()
			importStrikesFile(c.db, c.cfg.DataDir)
		})
		if err != nil {
			core.Warn("events: calendar refresh failed", core.F("error", core.ErrStr(err)))
		}
	})
}

func easterSunday(year int) time.Time {
	a, b, cc := year%19, year/100, year%100
	d, e := b/4, b%4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := cc/4, cc%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := ((h + l - 7*m + 114) % 31) + 1
	return time.Date(year, time.Month(month), day, 12, 0, 0, 0, time.UTC)
}

func importHolidays(db *core.DB) {
	y := time.UnixMilli(core.Now()).UTC().Year()
	type hol struct{ date, name string }
	for _, year := range []int{y, y + 1} {
		var hs []hol
		fixed := []struct {
			m, d int
			n    string
		}{{1, 1, "New Year"}, {1, 6, "Epiphany"}, {4, 25, "Liberation Day"}, {5, 1, "Labour Day"}, {6, 2, "Republic Day"}, {8, 15, "Ferragosto"}, {11, 1, "All Saints"}, {12, 8, "Immaculate Conception"}, {12, 25, "Christmas"}, {12, 26, "St Stephen"}}
		for _, f := range fixed {
			hs = append(hs, hol{time.Date(year, time.Month(f.m), f.d, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), f.n})
		}
		e := easterSunday(year)
		hs = append(hs, hol{e.Format("2006-01-02"), "Easter"}, hol{e.Add(24 * time.Hour).Format("2006-01-02"), "Easter Monday"})
		for _, h := range hs {
			start := core.DateParse(h.date + "T00:00:00+02:00")
			upsertCalendar(db, "computed", "holiday-"+h.date, "holiday", core.S(h.name), start, start+86400_000, "network", core.NullS{})
		}
	}
}

func (c *Collector) importStadiumFixtures() {
	var dates []string
	for _, d := range []int64{-1, 0, 1, 2, 3} {
		dates = append(dates, time.UnixMilli(core.Now()+d*86400_000).UTC().Format("20060102"))
	}
	for _, league := range []string{"soccer/ita.1", "soccer/uefa.champions", "soccer/uefa.europa"} {
		for _, date := range dates {
			url := "https://site.api.espn.com/apis/site/v2/sports/" + league + "/scoreboard?dates=" + date
			res, err := jsFetch(c, url, map[string]string{"User-Agent": espnUA, "Accept": "application/json"}, 0)
			if err != nil {
				panic(err)
			}
			if !res.ok {
				core.Warn("events: espn fetch failed", core.F("league", league), core.F("date", date), core.F("status", res.status))
				continue
			}
			data, perr := core.ParseJSON(res.body)
			if perr != nil {
				panic(perr)
			}
			evs, _ := getArr(data, "events")
			for _, ev := range evs {
				comps, _ := getArr(ev, "competitions")
				var comp any
				if len(comps) > 0 {
					comp = comps[0]
				}
				home := ""
				competitors, _ := getArr(comp, "competitors")
				for _, cp := range competitors {
					if ha, _ := getObj(cp, "homeAway"); ha == "home" {
						team, _ := getObj(cp, "team")
						if dn, ok := getObj(team, "displayName"); ok && dn != nil {
							home = core.JSString(dn)
						}
						break
					}
				}
				homeLower := strings.ToLower(home)
				if !strings.Contains(homeLower, "inter") && !strings.Contains(homeLower, "milan") {
					continue
				}
				dateV, _ := getObj(ev, "date")
				start := core.DateParse(core.JSString(dateV))
				if !core.Finite(start) {
					continue
				}
				id, _ := getObj(ev, "id")
				name, _ := getObj(ev, "name")
				upsertCalendar(c.db, "espn", core.JSString(id), "stadium", core.S(core.JSString(name)+" — San Siro"),
					start-3*3600_000, start+2*3600_000, "stations", core.S(strings.Join(sanSiroStations, ",")))
			}
		}
	}
}

func importStrikesFile(db *core.DB, dataDir string) {
	file := filepath.Join(dataDir, "calendar", "strikes.json")
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	j, perr := core.ParseJSON(string(b))
	arr, ok := j.([]any)
	if perr != nil || !ok {
		msg := "not an array"
		if perr != nil {
			msg = perr.Error()
		}
		core.Warn("events: strikes.json is not valid JSON", core.F("error", "SyntaxError: "+msg))
		return
	}
	for i, s := range arr {
		startS, _ := getObj(s, "start")
		endS, _ := getObj(s, "end")
		start, end := core.DateParse(core.JSString(startS)), core.DateParse(core.JSString(endS))
		if !core.Finite(start) || !core.Finite(end) || end <= start {
			core.Warn("events: skipping malformed strike entry", core.F("index", float64(i)))
			continue
		}
		scope := "network"
		if sc, _ := getObj(s, "scope"); sc == "stations" {
			scope = "stations"
		}
		title := core.S("Rail strike")
		if t, ok := getObj(s, "title"); ok && t != nil {
			title = core.S(core.JSString(t))
		}
		var stations core.NullS
		if scope == "stations" {
			st, _ := getArr(s, "stations")
			parts := make([]string, len(st))
			for k, x := range st {
				if x != nil {
					parts[k] = core.JSString(x)
				}
			}
			if j := strings.Join(parts, ","); j != "" {
				stations = core.S(j)
			}
		}
		upsertCalendar(db, "curated", "strike-"+core.JSString(startS)+"-"+core.FormatNumber(float64(i)), "strike", title, start, end, scope, stations)
	}
}

// eventFeatures is events.ts eventFeatures.
func eventFeatures(db *core.DB, serviceDate string, routeStopIDs []string) (strike core.NullF, hours core.NullF, holiday float64) {
	now := core.NowF()
	rows := db.Query("SELECT kind, start_epoch, end_epoch, scope, stations_csv FROM calendar_events WHERE kind != 'holiday' AND end_epoch >= ? - 3600_000 AND start_epoch <= ? + 24*3600_000", now, now)
	route := map[string]bool{}
	for _, s := range routeStopIDs {
		route[s] = true
	}
	var nearest core.NullF
	for _, r := range rows {
		relevant := r.S("scope").V == "network"
		if !relevant {
			for _, s := range strings.Split(r.S("stations_csv").Or(""), ",") {
				if s != "" && route[s] {
					relevant = true
					break
				}
			}
		}
		if !relevant {
			continue
		}
		st, en := r.N("start_epoch"), r.N("end_epoch")
		ongoing := now >= st && now <= en
		if r.S("kind").V == "strike" && (ongoing || st-now <= 3*3600_000) {
			strike = core.F64(1)
		}
		d := (st - now) / 3600_000
		if d <= 24 && (!nearest.Valid || math.Abs(d) < math.Abs(nearest.V)) {
			nearest = core.F64(d)
		}
	}
	h1 := db.Get("SELECT COUNT(*) AS n FROM calendar_events WHERE kind='holiday' AND start_epoch <= ? AND end_epoch > ?", now, now)
	h2 := db.Get("SELECT COUNT(*) AS n FROM calendar_events WHERE kind='holiday' AND date(start_epoch/1000, 'unixepoch', '+2 hours') = ?", serviceDate)
	if (h1 != nil && h1.N("n") > 0) || (h2 != nil && h2.N("n") > 0) {
		holiday = 1
	}
	if nearest.Valid {
		hours = core.F64(core.JSRound(nearest.V*10) / 10)
	}
	return
}

// upstreamFeatures is events.ts upstreamFeatures.
func upstreamFeatures(db *core.DB, nextStopID core.NullS) (maxDelay, delayed core.NullF) {
	if !nextStopID.Valid || nextStopID.V == "" {
		return
	}
	since := core.NowF() - 45*60_000
	r := db.Get("SELECT MAX(dep_delay_sec) AS mx, SUM(CASE WHEN dep_delay_sec >= 300 THEN 1 ELSE 0 END) AS n FROM train_stop_events WHERE stop_id=? AND actual_dep_epoch >= ? AND dep_delay_sec IS NOT NULL", nextStopID, since)
	if r == nil || !r.F("mx").Valid {
		return
	}
	return r.F("mx"), core.F64(r.F("n").Or(0))
}
