package gtfs

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/providers"
	"github.com/berry-13/treno/collector-go/internal/store"
)

const staleMs = 12 * 3600 * 1000

// DBPath is setup.ts dbPath.
func DBPath(cfg core.Config) string { return filepath.Join(cfg.DataDir, "db", "treno.db") }

// OpenTrenoDb is setup.ts openTrenoDb.
func OpenTrenoDb(cfg core.Config) (*core.DB, error) {
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "db"), 0o755); err != nil {
		return nil, err
	}
	db, err := core.OpenDB(DBPath(cfg))
	if err != nil {
		return nil, err
	}
	err = core.Catch(func() {
		store.EnsureGtfsTables(db)
		store.EnsureAtmTables(db)
		store.EnsureNormalizedTables(db)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// HTTPGet is overridable by the replay harness (all outbound HTTP goes
// through providers' client; the GTFS download uses this hook).
var HTTPGet = func(url, ua, accept string) (int, []byte, error) {
	// bounds the body too: a stalled download must not block later refreshes
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", core.RewriteURL(url), nil)
	if err != nil {
		return 0, nil, err
	}
	// same client as the providers: undici header order, no proxy env (Node's
	// fetch ignores HTTP(S)_PROXY too), system or embedded fallback roots
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Language", "*")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	res, err := providers.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := providers.DecodeBody(res)
	return res.StatusCode, b, err
}

func zipPath(cfg core.Config) string { return filepath.Join(cfg.DataDir, "gtfs", "trenord_gtfs.zip") }

// DownloadZip fetches the feed. The cached file is only replaced by
// InstallZip, once the feed has proven loadable.
func DownloadZip(cfg core.Config) ([]byte, error) {
	core.Info("gtfs: downloading feed", core.F("url", cfg.GtfsURL))
	status, b, err := HTTPGet(cfg.GtfsURL, cfg.UserAgent, "application/zip, */*")
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("gtfs download failed: HTTP %d", status)
	}
	return b, nil
}

// InstallZip loads a downloaded feed and then caches it on disk. On error the
// previous timetable and cached file are untouched. Caller holds the DB lock.
func InstallZip(cfg core.Config, db *core.DB, zip []byte) error {
	if err := loadZip(db, zip); err != nil {
		return err
	}
	path := zipPath(cfg)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	err := os.WriteFile(path+".tmp", zip, 0o644)
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		core.Warn("gtfs: could not cache the feed", core.F("error", core.ErrStr(err)))
	}
	return nil
}

// loadZip is LoadGtfsZip with SQLite panics turned into errors.
func loadZip(db *core.DB, zip []byte) error {
	return core.Catch(func() {
		if err := LoadGtfsZip(db, zip); err != nil {
			panic(err)
		}
	})
}

// ZipTime is when the cached feed was downloaded (epoch ms, 0 if missing).
func ZipTime(cfg core.Config) float64 {
	st, err := os.Stat(zipPath(cfg))
	if err != nil {
		return 0
	}
	return float64(st.ModTime().UnixMilli())
}

// ZipStale reports whether the cached feed is old enough that startup should
// have replaced it.
func ZipStale(cfg core.Config) bool { return core.NowF()-ZipTime(cfg) > staleMs }

// EnsureScheduleLoaded is setup.ts ensureScheduleLoaded, except that a failed
// download or load is only fatal when the DB holds no timetable yet.
func EnsureScheduleLoaded(cfg core.Config, db *core.DB) error {
	var zip []byte
	var err error
	cached := !ZipStale(cfg)
	if cached {
		zip, err = os.ReadFile(zipPath(cfg))
	} else {
		zip, err = DownloadZip(cfg)
	}
	db.Lock()
	defer db.Unlock()
	if err == nil && cached {
		err = loadZip(db, zip)
	} else if err == nil {
		err = InstallZip(cfg, db, zip)
	}
	if err != nil && db.Get("SELECT id FROM gtfs_feed_versions LIMIT 1") != nil {
		if cached {
			_ = os.Remove(zipPath(cfg)) // unusable: make the next attempt download
		}
		core.Warn("gtfs: load failed, keeping the current timetable", core.F("error", core.ErrStr(err)))
		return nil
	}
	return err
}
