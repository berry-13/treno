package collector

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

// Deterministic replay, GO side (twin of equiv/node-replay.ts): the real
// post-fetch path of pollMia/pollVt, real discovery and segment-stat
// refresh, under a virtual clock, over a make-trace.mjs trace.

type traceEvent struct {
	T      float64 `json:"t"`
	Src    string  `json:"src"`
	Num    string  `json:"num"`
	Origin string  `json:"origin"`
	Dep    float64 `json:"dep"`
	File   *string `json:"file"`
	Status float64 `json:"status"`
	Kind   string  `json:"kind"`
}

func (c *Collector) replayFindTracked(num, serviceDate string) *trackedRun {
	for _, sd := range []string{serviceDate, core.YmdPlusDays(serviceDate, -1)} {
		if tr, ok := c.tracked[sd+"|"+num]; ok {
			return tr
		}
	}
	tr := &trackedRun{trainNumber: num, serviceDate: serviceDate}
	c.setTracked(serviceDate+"|"+num, tr)
	return tr
}

func replayMain(args []string) {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: treno-equiv replay <trace.jsonl> <outDir>   (TRENO_DATA_DIR = copy of the base dir)")
		os.Exit(2)
	}
	tracePath, outDir := args[0], args[1]
	_ = os.MkdirAll(outDir, 0o755)
	core.LogOut, _ = os.Open(os.DevNull)
	if f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		core.LogOut = f
	}
	chFile, err := os.Create(filepath.Join(outDir, "ch.jsonl"))
	if err != nil {
		panic(err)
	}
	chw := bufio.NewWriterSize(chFile, 1<<20)
	chRows := 0
	store.CH.Capture = func(table, line string) {
		chw.WriteString(table)
		chw.WriteByte('\t')
		chw.WriteString(line)
		chw.WriteByte('\n')
		chRows++
	}

	cfg := core.LoadConfig()
	db, err := gtfs.OpenTrenoDb(cfg)
	if err != nil {
		panic(err)
	}
	c := New(db, cfg, nil)
	db.Lock()

	tf, err := os.Open(tracePath)
	if err != nil {
		panic(err)
	}
	var events []traceEvent
	sc := bufio.NewScanner(tf)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e traceEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			panic(err)
		}
		events = append(events, e)
	}
	zd, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			panic(err)
		}
		out, err := zd.DecodeAll(b, nil)
		if err != nil {
			panic(err)
		}
		return providers.TextDecodeNoBOM(out)
	}
	lastDiscovery, lastStats := math.Inf(-1), math.Inf(-1)
	calendarDone := false
	t0 := time.Now()
	for n, e := range events {
		core.SetFixedNow(int64(e.T))
		now := e.T
		if !calendarDone {
			calendarDone = true
			importHolidays(db) // ESPN unreachable offline → refreshCalendar stops after holidays
		}
		if now-lastDiscovery > 60_000 {
			lastDiscovery = now
			c.refreshDiscovery()
		}
		if now-lastStats > 600_000 {
			lastStats = now
			store.RefreshSegmentStats(db)
		}
		text := ""
		if e.Kind == "ok" || e.Kind == "same" {
			text = read(*e.File)
		} else if e.Kind == "bad" {
			text = core.Slice16(read(*e.File), 0, 200)
		}
		ok := e.Status >= 200 && e.Status < 300
		res := providers.FetchResult{OK: ok, Status: e.Status, Text: text, LatencyMs: 120}
		if !ok {
			res.Error = core.S("HTTP " + core.FormatNumber(e.Status))
		}
		if e.Src == "mia" {
			tr := c.replayFindTracked(e.Num, core.RomeYmd(int64(e.T)))
			f := providers.MiaFetch{Raw: text, Result: res}
			var perr error
			if ok {
				f.Snapshot, perr = providers.ParseMiaTrain(text)
				if f.Snapshot != nil {
					f.RelevantHash = providers.MiaRelevantHash(f.Snapshot)
				}
			}
			c.afterMiaFetch(tr, &f, perr, e.T, false)
		} else {
			ref := providers.VtTrainRef{TrainNumber: e.Num, OriginCode: e.Origin, DepartureEpochMs: e.Dep}
			tr := c.replayFindTracked(e.Num, core.RomeYmd(int64(e.Dep)))
			tr.vtRef = &ref
			f := providers.VtFetch{Raw: text, Result: res}
			var perr error
			if ok {
				f.Snapshot, perr = providers.ParseVtTrain(text, ref)
				if f.Snapshot != nil {
					f.RelevantHash = providers.VtRelevantHash(f.Snapshot)
				}
			}
			c.afterVtFetch(tr, ref, &f, perr, e.T, false)
		}
		if (n+1)%10000 == 0 {
			fmt.Fprintf(os.Stderr, "go replay: %d/%d (%ds)\n", n+1, len(events), int(time.Since(t0).Seconds()))
		}
	}
	chw.Flush()
	chFile.Close()
	_ = db.Close()
	fmt.Fprintf(os.Stderr, "go replay: done %d events in %ds, %d ch rows\n", len(events), int(time.Since(t0).Seconds()), chRows)
}

// ReplayMain is the `treno-equiv replay` entry point.
func ReplayMain(args []string) { replayMain(args) }
