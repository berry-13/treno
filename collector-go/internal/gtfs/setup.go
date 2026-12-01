package gtfs

import (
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
	req, err := http.NewRequest("GET", core.RewriteURL(url), nil)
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

// EnsureZip is setup.ts ensureZip.
func EnsureZip(cfg core.Config, fresh bool) ([]byte, error) {
	dir := filepath.Join(cfg.DataDir, "gtfs")
	_ = os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, "trenord_gtfs.zip")
	need := fresh
	if st, err := os.Stat(path); err != nil {
		need = true
	} else if core.Now()-st.ModTime().UnixMilli() > staleMs {
		need = true
	}
	if need {
		core.Info("gtfs: downloading feed", core.F("url", cfg.GtfsURL))
		status, b, err := HTTPGet(cfg.GtfsURL, cfg.UserAgent, "application/zip, */*")
		if err != nil {
			return nil, err
		}
		if status < 200 || status > 299 {
			return nil, fmt.Errorf("gtfs download failed: HTTP %d", status)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return nil, err
		}
		return b, nil
	}
	return os.ReadFile(path)
}

// EnsureScheduleLoaded is setup.ts ensureScheduleLoaded.
func EnsureScheduleLoaded(cfg core.Config, db *core.DB) error {
	zip, err := EnsureZip(cfg, false)
	if err != nil {
		return err
	}
	db.Lock()
	defer db.Unlock()
	return LoadGtfsZip(db, zip)
}

var _ = time.Second
