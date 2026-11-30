package core

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

// Reference values recorded from Node (equiv/gen-core-cases.ts).
type coreCases struct {
	Fmt    [][2]json.RawMessage `json:"fmt"`
	Walls  [][3]json.RawMessage `json:"walls"`
	Ymds   [][2]json.RawMessage `json:"ymds"`
	Hms    [][2]json.RawMessage `json:"hms"`
	Sec    [][2]json.RawMessage `json:"sec"`
	Rounds [][2]json.RawMessage `json:"rounds"`
	Strs   [][2]string          `json:"strs"`
}

func load(t *testing.T) coreCases {
	b, err := os.ReadFile("../../testdata/core-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var c coreCases
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func num(t *testing.T, r json.RawMessage) float64 {
	v, err := ParseJSON(string(r))
	if err != nil {
		t.Fatal(err)
	}
	return v.(float64)
}

func TestFormatNumberMatchesJS(t *testing.T) {
	for _, c := range load(t).Fmt {
		var want string
		_ = json.Unmarshal(c[1], &want)
		if got := FormatNumber(num(t, c[0])); got != want {
			t.Errorf("FormatNumber(%s) = %q, JS %q", c[0], got, want)
		}
	}
}

func TestRomeTimeMatchesJS(t *testing.T) {
	c := load(t)
	for _, w := range c.Walls {
		var ymd string
		_ = json.Unmarshal(w[0], &ymd)
		if got, want := RomeWallToEpoch(ymd, num(t, w[1])), num(t, w[2]); got != want {
			t.Errorf("RomeWallToEpoch(%s,%s) = %v, JS %v", ymd, w[1], got, want)
		}
	}
	for _, y := range c.Ymds {
		var want string
		_ = json.Unmarshal(y[1], &want)
		if got := RomeYmd(int64(num(t, y[0]))); got != want {
			t.Errorf("RomeYmd(%s) = %s, JS %s", y[0], got, want)
		}
	}
	for _, h := range c.Hms {
		var in string
		_ = json.Unmarshal(h[0], &in)
		got := HmsToSeconds(S(in))
		if string(h[1]) == "null" {
			if got.Valid {
				t.Errorf("HmsToSeconds(%q) = %v, JS null", in, got.V)
			}
		} else if !got.Valid || got.V != num(t, h[1]) {
			t.Errorf("HmsToSeconds(%q) = %+v, JS %s", in, got, h[1])
		}
	}
	for _, s := range c.Sec {
		var want string
		_ = json.Unmarshal(s[1], &want)
		if got := SecondsToHms(num(t, s[0])); got != want {
			t.Errorf("SecondsToHms(%s) = %s, JS %s", s[0], got, want)
		}
	}
}

func TestJSRound(t *testing.T) {
	for _, r := range load(t).Rounds {
		if got, want := JSRound(num(t, r[0])), num(t, r[1]); got != want || math.Signbit(got) != math.Signbit(want) && want != 0 {
			t.Errorf("JSRound(%s) = %v, JS %v", r[0], got, want)
		}
	}
}

func TestStringEscapingMatchesJS(t *testing.T) {
	for _, s := range load(t).Strs {
		if got := Stringify(s[0]); got != s[1] {
			t.Errorf("Stringify(%q) = %s, JS %s", s[0], got, s[1])
		}
	}
}

func TestParseKeepsJSObjectOrder(t *testing.T) {
	v, err := ParseJSON(`{"b":1,"2":2,"a":3,"1":4,"b":5,"01":6}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := Stringify(v), `{"1":4,"2":2,"b":5,"a":3,"01":6}`; got != want {
		t.Errorf("got %s want %s", got, want)
	}
	if got := Stringify(Obj{{K: "x", V: Undefined}, {K: "y", V: []any{Undefined, nil, NullF{}}}}); got != `{"y":[null,null,null]}` {
		t.Errorf("undefined handling: %s", got)
	}
}

func TestUTF16Slice(t *testing.T) {
	if got := UTF16Slice("ab😀cd", 3); got != "ab�" {
		t.Errorf("split pair: %q", got)
	}
	if got := UTF16Slice("ab😀cd", 4); got != "ab😀" {
		t.Errorf("whole pair: %q", got)
	}
	if UTF16Len("é😀") != 3 {
		t.Error("UTF16Len")
	}
}

func TestStringToNumber(t *testing.T) {
	cases := map[string]float64{"": 0, " 12 ": 12, "1e3": 1000, "0x10": 16, ".5": 0.5, "5.": 5, "-Infinity": math.Inf(-1)}
	for in, want := range cases {
		if got := StringToNumber(in); got != want {
			t.Errorf("Number(%q) = %v want %v", in, got, want)
		}
	}
	for _, in := range []string{"abc", "1e", "--1", "0x", "1_000"} {
		if got := StringToNumber(in); !math.IsNaN(got) {
			t.Errorf("Number(%q) = %v want NaN", in, got)
		}
	}
}
