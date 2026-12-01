package collector

import (
	"math"
	"testing"

	"github.com/berry-13/treno/collector-go/internal/core"
)

func TestPollIntervalMs(t *testing.T) {
	cfg := core.Config{RunCooldownMinutes: 15}
	now := 1_795_330_000_000.0
	min := 60_000.0
	cases := []struct {
		name string
		tr   trackedRun
		want float64
	}{
		{"watch", trackedRun{watch: true, schedArrEpoch: core.F64(now - 1e9)}, 25_000},
		{"past arrival + grace", trackedRun{schedArrEpoch: core.F64(now - 16*min)}, math.Inf(1)},
		{"arrived", trackedRun{lastStatus: core.S("arrived"), hasState: true}, math.Inf(1)},
		{"cancelled", trackedRun{lastStatus: core.S("cancelled"), hasState: true}, math.Inf(1)},
		{">60 min", trackedRun{schedDepEpoch: core.F64(now + 61*min)}, 300_000},
		{">30 min", trackedRun{schedDepEpoch: core.F64(now + 31*min)}, 120_000},
		{">10 min", trackedRun{schedDepEpoch: core.F64(now + 11*min)}, 60_000},
		{"<=10 min", trackedRun{schedDepEpoch: core.F64(now + 10*min)}, 30_000},
		{"running", trackedRun{schedDepEpoch: core.F64(now - min), schedArrEpoch: core.F64(now + min)}, 30_000},
	}
	for _, c := range cases {
		c := c
		if got := pollIntervalMs(&c.tr, cfg, now); got != c.want {
			t.Errorf("%s: %v want %v", c.name, got, c.want)
		}
	}
}

func TestBareTrainNumber(t *testing.T) {
	for in, want := range map[string]string{"RE_11 - 2174": "2174", "2174": "2174", "A - B - 77 ": "77", "X - ": "X - "} {
		if got := bareTrainNumber(core.S(in)); got.V != want {
			t.Errorf("%q → %q want %q", in, got.V, want)
		}
	}
}

func TestTrustAgreementAndLadder(t *testing.T) {
	health := map[string]string{}
	mia := trustCandidate{source: "mia", value: 120.0, observedAt: core.F64(2000)}
	vt := trustCandidate{source: "viaggiatreno", value: 150.0, observedAt: core.F64(1000)}
	r := resolveTrust("current_delay", []trustCandidate{mia, vt}, health, 60)
	if r.chosen.source != "mia" || r.disagreement.V != 30 {
		t.Fatalf("agreement window: %+v %q", r.chosen, r.reason)
	}
	vt.value = 400.0
	r = resolveTrust("current_delay", []trustCandidate{mia, vt}, health, 60)
	if r.chosen.source != "viaggiatreno" || r.reason != "viaggiatreno:HIGH beats mia:MEDIUM (current_delay trust table); disagreement 280s" {
		t.Fatalf("ladder: %s %q", r.chosen.source, r.reason)
	}
	r = resolveTrust("current_delay", []trustCandidate{mia, vt}, map[string]string{"viaggiatreno": "PAUSED"}, 60)
	if r.chosen.source != "mia" {
		t.Fatalf("PAUSED demotion: %s %q", r.chosen.source, r.reason)
	}
}

func TestHourTableIsV8(t *testing.T) {
	// a few entries where Go's math.Sin differs from V8 in the last ulp
	if hourSinCos[2][0] != 0.49999999999999994 || hourSinCos[0][1] != 1 {
		t.Fatal("hour table not from V8")
	}
}
