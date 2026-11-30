// Package collector ports packages/collector's daemon: discovery, the
// adaptive poller, the ingest pipeline (fusion, trust, heuristic + residual
// prediction), notifications, weather/calendar context and probes.
package collector

import (
	"math"
	"sort"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// trust.ts (GOAL.md §77): declarative per-field trust table.

var levelRank = map[string]int{"HIGH": 3, "MEDIUM": 2, "LOW": 1}
var rankLevel = []string{"", "LOW", "MEDIUM", "HIGH"}

type trustRule struct {
	perSource map[string]string
	freshest  bool
}

var fieldTrust = map[string]trustRule{
	"actual_stop_time": {perSource: map[string]string{"mia": "HIGH", "viaggiatreno": "HIGH"}},
	"current_delay":    {perSource: map[string]string{"viaggiatreno": "HIGH", "mia": "MEDIUM"}},
	"position":         {perSource: map[string]string{}, freshest: true},
}

var infraSources = map[string]bool{"mia": true, "viaggiatreno": true, "gtfsrt": true}

type trustCandidate struct {
	source     string
	value      any // float64 for delay, core.Obj for position
	observedAt core.NullF
	trust      core.NullS // effective trust (null when a rule picked)
	rank       int
}

type trustResolution struct {
	chosen       *trustCandidate
	runnerUp     *trustCandidate
	disagreement core.NullF
	reason       string
}

func healthState(s string) string {
	u := strings.ToUpper(s)
	if u == "HEALTHY" || u == "DEGRADED" || u == "PAUSED" {
		return u
	}
	return "UNKNOWN"
}

func demote(level, state string) string {
	if state != "DEGRADED" && state != "PAUSED" {
		return level
	}
	steps := 1
	if state == "PAUSED" {
		steps = 2
	}
	r := levelRank[level] - steps
	if r < 1 {
		r = 1
	}
	return rankLevel[r]
}

func levelLabel(t core.NullS) string {
	if t.Valid {
		return t.V
	}
	return "RULE"
}

// jsCmp turns a JS comparator chain result into an int, treating NaN as 0
// (Array.prototype.sort coerces NaN to +0) and honouring `a || b` chaining.
func orCmp(vals ...float64) float64 {
	for _, v := range vals {
		if v != 0 && !math.IsNaN(v) {
			return v
		}
	}
	return 0
}

func obsOrNegInf(n core.NullF) float64 {
	if n.Valid {
		return n.V
	}
	return math.Inf(-1)
}

func byFreshnessDesc(a, b *trustCandidate) float64 {
	return obsOrNegInf(b.observedAt) - obsOrNegInf(a.observedAt)
}

func byName(a, b *trustCandidate) float64 {
	switch {
	case a.source < b.source:
		return -1
	case a.source > b.source:
		return 1
	}
	return 0
}

type degradation struct{ source, from, to, state string }

// resolveTrust is trust.ts resolveTrust.
func resolveTrust(field string, cands []trustCandidate, health map[string]string, agreementSec float64) trustResolution {
	rule := fieldTrust[field]
	var degraded []degradation
	resolved := make([]*trustCandidate, len(cands))
	for i := range cands {
		c := cands[i]
		from := rule.perSource[c.source]
		if from == "" {
			from = "LOW"
		}
		state, ok := health[c.source]
		if !ok {
			state = "UNKNOWN"
		}
		to := demote(from, state)
		if to != from {
			degraded = append(degraded, degradation{c.source, from, to, state})
		}
		if rule.freshest {
			c.trust = core.NullS{}
		} else {
			c.trust = core.S(to)
		}
		c.rank = levelRank[to]
		resolved[i] = &c
	}
	if len(resolved) == 0 {
		return trustResolution{reason: "no candidates for " + field}
	}
	var ranked []*trustCandidate
	var reason string
	if rule.freshest {
		var infra []*trustCandidate
		for _, c := range resolved {
			if infraSources[c.source] {
				infra = append(infra, c)
			}
		}
		if len(infra) == 0 {
			infra = resolved
		}
		ranked = append([]*trustCandidate(nil), infra...)
		sort.SliceStable(ranked, func(i, j int) bool {
			a, b := ranked[i], ranked[j]
			return orCmp(byFreshnessDesc(a, b), float64(b.rank-a.rank), byName(a, b)) < 0
		})
		ages := make([]string, len(ranked))
		for i, c := range ranked {
			o := "?"
			if c.observedAt.Valid {
				o = core.FormatNumber(c.observedAt.V)
			}
			ages[i] = c.source + "@" + o
		}
		reason = ranked[0].source + " wins: freshest infrastructure observation (" + strings.Join(ages, " vs ") + ")"
	} else {
		ranked = append([]*trustCandidate(nil), resolved...)
		sort.SliceStable(ranked, func(i, j int) bool {
			a, b := ranked[i], ranked[j]
			return orCmp(float64(b.rank-a.rank), byFreshnessDesc(a, b), byName(a, b)) < 0
		})
		chosen := ranked[0]
		var runner *trustCandidate
		for _, c := range ranked {
			if c.source != chosen.source {
				runner = c
				break
			}
		}
		if agreementSec > 0 && runner != nil {
			fr := append([]*trustCandidate(nil), resolved...)
			sort.SliceStable(fr, func(i, j int) bool {
				return orCmp(byFreshnessDesc(fr[i], fr[j]), byName(fr[i], fr[j])) < 0
			})
			fresher := fr[0]
			dv := math.Abs(core.ToNumber(chosen.value) - core.ToNumber(fresher.value))
			if fresher.source != chosen.source && fresher.observedAt.Valid && chosen.observedAt.Valid &&
				fresher.observedAt.V > chosen.observedAt.V && core.Finite(dv) && dv <= agreementSec {
				idx := -1
				for i, c := range ranked {
					if c == fresher {
						idx = i
						break
					}
				}
				if idx > 0 {
					ranked = append(ranked[:idx:idx], ranked[idx+1:]...)
				}
				ranked = append([]*trustCandidate{fresher}, ranked...)
				reason = fresher.source + " fresher and agrees with " + chosen.source + " within " + core.FormatNumber(agreementSec) +
					"s (delta " + core.FormatNumber(core.JSRound(dv)) + "s); freshness decides (" + field + ")"
				return finishTrust(ranked, degraded, reason)
			}
		}
		switch {
		case runner == nil:
			reason = chosen.source + ": sole candidate (" + field + ", trust " + levelLabel(chosen.trust) + ")"
		case chosen.rank > runner.rank:
			reason = chosen.source + ":" + levelLabel(chosen.trust) + " beats " + runner.source + ":" + levelLabel(runner.trust) + " (" + field + " trust table)"
		default:
			by := ""
			if chosen.observedAt.Valid && runner.observedAt.Valid {
				by = ", fresher by " + core.FormatNumber(core.JSRound((chosen.observedAt.V-runner.observedAt.V)/1000)) + "s"
			}
			reason = chosen.source + " and " + runner.source + " equal trust " + levelLabel(chosen.trust) + by + "; fresher wins (" + field + ")"
		}
	}
	return finishTrust(ranked, degraded, reason)
}

func finishTrust(ranked []*trustCandidate, degraded []degradation, reason string) trustResolution {
	chosen := ranked[0]
	var runner *trustCandidate
	for _, c := range ranked {
		if c.source != chosen.source {
			runner = c
			break
		}
	}
	var dis core.NullF
	if runner != nil {
		a, aok := chosen.value.(float64)
		b, bok := runner.value.(float64)
		if aok && bok {
			dis = core.F64(core.JSRound(math.Abs(a - b)))
		}
	}
	if dis.Valid {
		reason += "; disagreement " + core.FormatNumber(dis.V) + "s"
	}
	if len(degraded) > 0 {
		parts := make([]string, len(degraded))
		for i, d := range degraded {
			parts[i] = d.source + " " + d.from + "->" + d.to + " (" + d.state + ")"
		}
		reason += "; degraded " + strings.Join(parts, ", ")
	}
	return trustResolution{chosen: chosen, runnerUp: runner, disagreement: dis, reason: reason}
}
