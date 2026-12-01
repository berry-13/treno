package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// Fixtures recorded from the Node providers (equiv/make-parse-fixtures.ts):
// archived MIA/ViaggiaTreno payloads + synthetic edge cases, each with the
// TypeScript parser's JSON output and relevant hash. The Go parser must
// reproduce them byte for byte.
func TestParseMatchesNodeFixtures(t *testing.T) {
	b, err := os.ReadFile("../../testdata/parse-fixtures.jsonl.zst")
	if err != nil {
		t.Fatal(err)
	}
	d, _ := zstd.NewReader(nil)
	raw, err := d.DecodeAll(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 8<<20), 8<<20)
	n := 0
	for sc.Scan() {
		var fx struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
			Raw  string `json:"raw"`
			Ref  *struct {
				TrainNumber      string  `json:"trainNumber"`
				OriginCode       string  `json:"originCode"`
				DepartureEpochMs float64 `json:"departureEpochMs"`
			} `json:"ref"`
			Snap json.RawMessage `json:"snap"`
			Rel  string          `json:"rel"`
			Err  string          `json:"err"`
		}
		if err := json.Unmarshal(sc.Bytes(), &fx); err != nil {
			t.Fatal(err)
		}
		// the Node JSON line itself is the reference for the snapshot bytes
		node, _ := core.ParseJSON(sc.Text())
		wantSnap := ""
		if v, ok := node.(core.Obj).Get("snap"); ok {
			wantSnap = core.Stringify(v)
		}
		var snap *Snapshot
		var perr error
		if fx.Kind == "mia" {
			snap, perr = ParseMiaTrain(fx.Raw)
		} else {
			snap, perr = ParseVtTrain(fx.Raw, VtTrainRef{TrainNumber: fx.Ref.TrainNumber, OriginCode: fx.Ref.OriginCode, DepartureEpochMs: fx.Ref.DepartureEpochMs})
		}
		n++
		if fx.Err != "" {
			if perr == nil || perr.Error() != fx.Err {
				t.Errorf("%s: want error %q, got %v", fx.Name, fx.Err, perr)
			}
			continue
		}
		if perr != nil {
			t.Errorf("%s: unexpected error %v", fx.Name, perr)
			continue
		}
		got, rel := "null", ""
		if snap != nil {
			got = core.Stringify(snap.JSON())
			if fx.Kind == "mia" {
				rel = MiaRelevantHash(snap)
			} else {
				rel = VtRelevantHash(snap)
			}
		}
		if got != wantSnap {
			t.Errorf("%s: snapshot differs\n go:   %.400s\n node: %.400s", fx.Name, got, wantSnap)
		}
		if rel != fx.Rel {
			t.Errorf("%s: relevant hash %s, node %s", fx.Name, rel, fx.Rel)
		}
	}
	if n < 250 {
		t.Fatalf("only %d fixtures", n)
	}
	t.Logf("%d Node-recorded fixtures matched", n)
}

func TestVtAutocomplete(t *testing.T) {
	refs := ParseVtAutocomplete("2177 - MILANO CENTRALE|2177-S01700-1795302000000\n\nbad\nX|a-b\n24386 - X|24-386-S01-1795302000\n")
	if len(refs) != 2 || refs[0].TrainNumber != "2177" || refs[0].OriginCode != "S01700" || refs[0].DepartureEpochMs != 1795302000000 {
		t.Fatalf("refs %+v", refs)
	}
	if refs[1].TrainNumber != "24-386" || refs[1].DepartureEpochMs != 1795302000000 {
		t.Fatalf("seconds-scale epoch / dashed number: %+v", refs[1])
	}
}

func TestDecodeWaitMessage(t *testing.T) {
	cases := []struct {
		in   string
		eta  float64
		flag string
	}{{"in arrivo", 45, ""}, {" 3 min", 180, ""}, {"12 minuti", 720, ""}, {"Ricalcolo", -1, "RECALC"}, {"linea sospesa", -1, "NO_SERVICE"}, {"boh", -1, ""}}
	for _, c := range cases {
		eta, flag := DecodeWaitMessage(core.S(c.in))
		if (c.eta < 0) == eta.Valid || (eta.Valid && eta.V != c.eta) || flag.Or("") != c.flag {
			t.Errorf("%q → %+v %+v", c.in, eta, flag)
		}
	}
}
