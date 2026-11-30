package providers

import (
	"os"
	"regexp"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

const (
	AtmSource  = "giromilano"
	AtmBase    = "https://giromilano.atm.it/proxy.tpportal/api/tpPortal"
	AtmGtfsURL = "https://dati.comune.milano.it/gtfs.zip"
)

// AtmWaitMessage is atm.ts AtmWaitMessage.
type AtmWaitMessage struct {
	Line    core.NullS
	Message core.NullS
}

// AtmStopSnapshot is atm.ts AtmStopSnapshot.
type AtmStopSnapshot struct {
	StopID       string
	Raw          string
	Result       FetchResult
	WaitMessages []AtmWaitMessage
}

func objValues(o core.Obj) []any {
	out := make([]any, len(o))
	for i, kv := range o {
		out[i] = kv.V
	}
	return out
}

func strField(o core.Obj, k string) (string, bool) {
	v, ok := o.Get(k)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func extractWaitMessages(node any, out *[]AtmWaitMessage, depth int) {
	if depth > 6 || node == nil {
		return
	}
	switch t := node.(type) {
	case []any:
		for _, item := range t {
			extractWaitMessages(item, out, depth+1)
		}
	case core.Obj:
		if msg, ok := strField(t, "WaitMessage"); ok {
			var line core.NullS
			if s, ok := strField(t, "Line"); ok {
				line = core.S(s)
			} else if s, ok := strField(t, "line"); ok {
				line = core.S(s)
			} else if s, ok := strField(t, "Code"); ok {
				line = core.S(s)
			}
			*out = append(*out, AtmWaitMessage{Line: line, Message: core.S(msg)})
		}
		for _, v := range objValues(t) {
			extractWaitMessages(v, out, depth+1)
		}
	}
}

// ExtractWaitMessages parses a stop payload (exported for tests).
func ExtractWaitMessages(text string) []AtmWaitMessage {
	out := []AtmWaitMessage{}
	j, err := core.ParseJSON(text)
	if err != nil {
		return []AtmWaitMessage{}
	}
	extractWaitMessages(j, &out, 0)
	return out
}

// FetchAtmStop is atm.ts fetchAtmStop.
func FetchAtmStop(stopID, userAgent string) AtmStopSnapshot {
	return FetchAtmStopAfter(nil, stopID, userAgent)
}

// FetchAtmStopAfter is FetchAtmStop with a pre-queued gate slot.
func FetchAtmStopAfter(w *Waiter, stopID, userAgent string) AtmStopSnapshot {
	u := AtmBase + "/geodata/pois/stops/" + core.EncodeURIComponent(stopID)
	res := PoliteFetch(u, PoliteOptions{Source: AtmSource, UserAgent: userAgent, Pre: w})
	wm := []AtmWaitMessage{}
	if res.OK {
		wm = ExtractWaitMessages(res.Text)
	}
	return AtmStopSnapshot{StopID: stopID, Raw: res.Text, Result: res, WaitMessages: wm}
}

// AtmConfiguredStops is atm.ts atmConfiguredStops.
func AtmConfiguredStops() []string {
	out := []string{}
	for _, s := range strings.Split(os.Getenv("TRENO_ATM_STOPS"), ",") {
		s = strings.TrimFunc(s, isJSWS)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// FetchAtmGtfsZip is atm.ts fetchAtmGtfsZip.
func FetchAtmGtfsZip(userAgent string) []byte {
	ok, status, b, errS := PoliteFetchBytes(AtmGtfsURL, PoliteOptions{Source: "atm-gtfs", UserAgent: userAgent, TimeoutMs: 120000, Retries: 1})
	if !ok || b == nil {
		core.Warn("atm gtfs: download failed — staying rail-only", core.F("status", status), core.F("error", errS))
		return nil
	}
	return b
}

var waitMinRe = regexp.MustCompile(`^(\d+)\s*(?:min|minute|minuti)`)

// DecodeWaitMessage is atm.ts decodeWaitMessage.
func DecodeWaitMessage(msg core.NullS) (eta core.NullF, flag core.NullS) {
	if !msg.Valid {
		return
	}
	m := strings.ToLower(strings.TrimFunc(msg.V, isJSWS))
	if m == "in arrivo" || m == "in arrivo." {
		return core.F64(45), core.NullS{}
	}
	if mm := waitMinRe.FindStringSubmatch(m); mm != nil {
		return core.F64(core.StringToNumber(mm[1]) * 60), core.NullS{}
	}
	if strings.Contains(m, "ricalcolo") {
		return core.NullF{}, core.S("RECALC")
	}
	if strings.Contains(m, "no serv") || strings.Contains(m, "non in servizio") || strings.Contains(m, "sospesa") {
		return core.NullF{}, core.S("NO_SERVICE")
	}
	return
}

// MetroLineStatus is atm.ts MetroLineStatus.
type MetroLineStatus struct {
	Line      string
	Direction core.NullS
	Status    core.NullS
	Disrupted bool
}

// JSON is the object passed as `raw` to insertServiceAlert (literal order).
func (m MetroLineStatus) JSON() core.Obj {
	return core.Obj{{K: "line", V: m.Line}, {K: "direction", V: m.Direction}, {K: "status", V: m.Status}, {K: "disrupted", V: m.Disrupted}}
}

var disruptedRe = regexp.MustCompile(`disagi|ferm|sosp|lent|ritard|irregol|chius`)

// FetchMetroStatus is atm.ts fetchMetroStatus.
func FetchMetroStatus(userAgent string) []MetroLineStatus {
	return FetchMetroStatusAfter(nil, userAgent)
}

// FetchMetroStatusAfter is FetchMetroStatus with a pre-queued gate slot.
func FetchMetroStatusAfter(w *Waiter, userAgent string) []MetroLineStatus {
	res := PoliteFetch(AtmBase+"/tpl/atm/sm", PoliteOptions{Source: AtmSource, UserAgent: userAgent, Pre: w})
	if !res.OK {
		return nil
	}
	j, err := core.ParseJSON(res.Text)
	if err != nil {
		return nil
	}
	var out []MetroLineStatus
	var visit func(node any, depth int)
	visit = func(node any, depth int) {
		if depth > 6 || node == nil {
			return
		}
		switch t := node.(type) {
		case []any:
			for _, item := range t {
				visit(item, depth+1)
			}
		case core.Obj:
			pick := func(a, b string) core.NullS {
				if s, ok := strField(t, a); ok {
					return core.S(s)
				}
				if s, ok := strField(t, b); ok {
					return core.S(s)
				}
				return core.NullS{}
			}
			line := pick("Line", "line")
			desc := pick("Description", "description")
			status := pick("Status", "status")
			if line.Valid && (desc.Valid || status.Valid) {
				s := strings.ToLower(desc.Or("") + " " + status.Or(""))
				out = append(out, MetroLineStatus{Line: line.V, Direction: desc, Status: core.CoalesceS(status, desc), Disrupted: disruptedRe.MatchString(s)})
			}
			for _, v := range objValues(t) {
				visit(v, depth+1)
			}
		}
	}
	visit(j, 0)
	return out
}
