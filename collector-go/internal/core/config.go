package core

import (
	"os"
	"path/filepath"
)

// Config mirrors packages/core/src/config.ts — same env vars, same defaults.
type Config struct {
	DataDir            string
	UserAgent          string
	MaxTrackedRuns     float64
	RunCooldownMinutes float64
	MinPollSeconds     float64
	GtfsURL            string
}

func envOr(k, d string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return d
}

// LoadConfig reads the environment. The Node default data dir is
// <repoRoot>/data; the Go binary has no repo root, so it defaults to ./data.
func LoadConfig() Config {
	dataDir := envOr("TRENO_DATA_DIR", filepath.Join(".", "data"))
	_ = os.MkdirAll(dataDir, 0o755)
	return Config{
		DataDir:            dataDir,
		UserAgent:          envOr("TRENO_USER_AGENT", "treno-collector/0.1 (independent transit prediction research; conservative polling; contact via github)"),
		MaxTrackedRuns:     StringToNumber(envOr("TRENO_MAX_TRACKED", "80")),
		RunCooldownMinutes: StringToNumber(envOr("TRENO_RUN_COOLDOWN_MIN", "15")),
		MinPollSeconds:     StringToNumber(envOr("TRENO_MIN_POLL_SEC", "20")),
		GtfsURL:            envOr("TRENO_GTFS_URL", "https://www.dati.lombardia.it/download/3z4k-mxz9/application/zip"),
	}
}
