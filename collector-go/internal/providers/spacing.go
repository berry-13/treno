package providers

import (
	"os"
	"sync"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// Per-source gate spacing (minimum ms between two admitted requests).
//
// Defaults are http.ts's 400 ms, which is also what the Node collector
// really achieves: in the 30-min replay side-by-side with a ViaggiaTreno
// backlog and no probe due, Node sent 8,966 VT requests/h and Go at 400 ms
// 8,962/h (MIA 8,962 vs 8,926). An earlier reading of "~470 ms effective"
// came from provider_health counts, which miss the duplicate national-rail
// probe requests Node spends gate slots on; the stub's per-client counts show
// Node's gate running at the full 400 ms. The knobs let a deployment go
// slower (e.g. 470 ms = ~15 % fewer VT requests) without a rebuild:
//
//	TRENO_VT_MIN_INTERVAL_MS   default 400 (ViaggiaTreno)
//	TRENO_MIA_MIN_INTERVAL_MS  default 400 (Trenord MIA)
//
// Other sources (ATM) keep 400 ms.
const (
	DefaultVtSpacingMs  = 400
	DefaultMiaSpacingMs = 400
	defaultSpacingMs    = 400
)

var (
	spacingOnce sync.Once
	vtSpacing   int64
	miaSpacing  int64
)

func envMs(name string, def int64) int64 {
	v, ok := os.LookupEnv(name)
	if !ok || v == "" {
		return def
	}
	n := core.StringToNumber(v)
	if !core.Finite(n) || n < 0 {
		core.Warn("http: ignoring invalid "+name, core.F("value", v), core.F("default", float64(def)))
		return def
	}
	return int64(n)
}

// SourceSpacing returns the gate spacing for a source.
func SourceSpacing(source string) int64 {
	spacingOnce.Do(func() {
		vtSpacing = envMs("TRENO_VT_MIN_INTERVAL_MS", DefaultVtSpacingMs)
		miaSpacing = envMs("TRENO_MIA_MIN_INTERVAL_MS", DefaultMiaSpacingMs)
	})
	switch source {
	case VtSource:
		return vtSpacing
	case MiaSource:
		return miaSpacing
	}
	return defaultSpacingMs
}
