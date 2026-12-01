// treno-collector is the Go port of packages/collector/src/index.ts.
//
//	treno-collector [--watch=4307,2222] [--duration=SEC] [--once]
//
// Same env vars, same data dir layout, same SQLite schema and ClickHouse
// rows as the Node collector (see docs/go-collector.md).
package main

import (
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/berry-13/treno/collector-go/internal/collector"
	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/selfcheck"
	"github.com/berry-13/treno/collector-go/internal/store"
)

func parseArgs(args []string) (watch []string, duration float64, hasDuration, once bool) {
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--watch="):
			for _, n := range strings.Split(a[8:], ",") {
				if t := strings.TrimSpace(n); t != "" {
					watch = append(watch, t)
				}
			}
		case strings.HasPrefix(a, "--duration="):
			duration, hasDuration = core.StringToNumber(a[11:]), true
		case a == "--once":
			once = true
		}
	}
	return
}

func main() {
	for _, a := range os.Args[1:] {
		if a == "--selfcheck" || strings.HasPrefix(a, "--selfcheck=") {
			cfg := core.LoadConfig()
			os.Exit(selfcheck.Main(strings.TrimPrefix(strings.TrimPrefix(a, "--selfcheck"), "="), cfg.GtfsURL, cfg.UserAgent))
		}
	}
	watch, duration, hasDuration, once := parseArgs(os.Args[1:])
	cfg := core.LoadConfig()
	w := make([]any, len(watch))
	for i, x := range watch {
		w[i] = x
	}
	core.Info("collector: starting", core.F("dataDir", cfg.DataDir), core.F("watch", w), core.F("ua", cfg.UserAgent), core.F("impl", "go"))
	db, err := gtfs.OpenTrenoDb(cfg)
	if err != nil {
		fatal(err)
	}
	if err := gtfs.EnsureScheduleLoaded(cfg, db); err != nil {
		fatal(err)
	}
	c := collector.New(db, cfg, watch)
	if once {
		c.RunOnce()
		time.Sleep(30 * time.Second)
		c.RunOnce()
		core.Info("collector: once pass complete", core.F("tracked", float64(c.TrackedCount())))
		store.CH.Close()
		db.Lock()
		_ = db.Close()
		return
	}
	c.Start()
	shutdown := func() {
		core.Info("collector: shutting down", core.F("tracked", float64(c.TrackedCount())))
		c.Shutdown()
		os.Exit(0)
	}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	var timeout <-chan time.Time
	if hasDuration {
		d := duration * 1000
		if !core.Finite(d) || d < 1 {
			d = 1 // setTimeout(NaN) fires immediately
		}
		timeout = time.After(time.Duration(d) * time.Millisecond)
	}
	select {
	case <-sig:
	case <-timeout:
	}
	shutdown()
}

func fatal(err error) {
	core.Error("collector: fatal", core.F("error", core.ErrStr(err)))
	os.Exit(1)
}
