package collector

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// model.ts + gbm.ts (serving side only).

const residualModelVersion = "heuristic-v1+residual-v1"

type gbTree struct {
	F     *float64 `json:"f"`
	Thr   *float64 `json:"thr"`
	Left  *gbTree  `json:"left"`
	Right *gbTree  `json:"right"`
	Leaf  *float64 `json:"leaf"`
}

type gbmForest struct {
	Base  float64   `json:"base"`
	LR    float64   `json:"lr"`
	Trees []*gbTree `json:"trees"`
}

func predictTree(t *gbTree, x []float64) float64 {
	n := t
	for n.Leaf == nil {
		f := int(*n.F)
		v := math.NaN()
		if f >= 0 && f < len(x) {
			v = x[f]
		}
		if v <= *n.Thr {
			n = n.Left
		} else {
			n = n.Right
		}
	}
	return *n.Leaf
}

func predictGBM(m *gbmForest, x []float64) float64 {
	p := m.Base
	for _, t := range m.Trees {
		p += m.LR * predictTree(t, x)
	}
	return p
}

type conformalBucket struct {
	MaxHorizonSec float64 `json:"maxHorizonSec"`
	OffsetSec     float64 `json:"offsetSec"`
}

type residualModel struct {
	Version   string            `json:"version"`
	ValMae    json.RawMessage   `json:"valMae"`
	Ridge     []float64         `json:"ridge"`
	Pin10     []float64         `json:"pin10"`
	Pin90     []float64         `json:"pin90"`
	Conformal []conformalBucket `json:"conformal"`
	Method    string            `json:"method"`
	GBM       *gbmForest        `json:"gbm"`
	Stack     *struct {
		GBM    *gbmForest `json:"gbm"`
		Weight float64    `json:"weight"`
	} `json:"stack"`
	RouteEncoding map[string]float64 `json:"routeEncoding"`
}

type modelCache struct {
	file  string
	mtime int64
	model *residualModel
	set   bool
}

// getResidualModel is model.ts getResidualModel: reload on mtime change.
func (c *Collector) getResidualModel() *residualModel {
	file := filepath.Join(c.cfg.DataDir, "models", "residual-v1.json")
	st, err := os.Stat(file)
	if err == nil {
		mt := st.ModTime().UnixNano()
		if c.model.set && c.model.file == file && c.model.mtime == mt {
			return c.model.model
		}
		b, rerr := os.ReadFile(file)
		var m residualModel
		if rerr == nil {
			if jerr := json.Unmarshal(b, &m); jerr == nil {
				c.model = modelCache{file: file, mtime: mt, model: &m, set: true}
				valMae := any(nil)
				if len(m.ValMae) > 0 {
					if v, perr := core.ParseJSON(string(m.ValMae)); perr == nil {
						valMae = v
					}
				}
				core.Info("residual model loaded", core.F("version", m.Version), core.F("valMae", valMae))
				return &m
			}
		}
	}
	if _, derr := os.Stat(filepath.Join(c.cfg.DataDir, "models")); derr != nil {
		return nil
	}
	c.model = modelCache{file: file, mtime: 0, model: nil, set: true}
	return nil
}

func routeEncodingFor(m *residualModel, routeID core.NullS) float64 {
	if !routeID.Valid || routeID.V == "" || m.RouteEncoding == nil {
		return 0
	}
	return m.RouteEncoding[routeID.V]
}

// featureInput is model.ts FeatureInput.
type featureInput struct {
	generatedAt                                 float64
	schedArrEpoch, operatorEtaEpoch             core.NullF
	ourP50, ourP10, ourP90                      float64
	anchorKind                                  core.NullS
	remainingSegments, statsCoverage            float64
	corridorAdjustSec, operatorWeight           float64
	independentP50                              core.NullF
	originDepDelay, trainHistoryDelay           core.NullF
	networkDelay, operatorEtaDrift              core.NullF
	alertsRun, alertsRoute, precipMm            core.NullF
	strikeActive, eventHoursToStart, holiday    core.NullF
	upstreamMaxDelay, upstreamDelayed           core.NullF
	routeEncSec, etaAccelSec, delaySourceSpread core.NullF
}

func capv(v, lim float64) float64 { return math.Max(-lim, math.Min(lim, v)) }

// featureRow is model.ts featureRow.
func featureRow(x featureInput) []float64 {
	horizon := 1800.0
	if x.schedArrEpoch.Valid {
		horizon = math.Max(0, (x.schedArrEpoch.V-x.generatedAt)/1000)
	}
	opDelay := 0.0
	if x.operatorEtaEpoch.Valid && x.schedArrEpoch.Valid {
		opDelay = capv((x.operatorEtaEpoch.V-x.schedArrEpoch.V)/1000, 1800)
	}
	ourDelay := 0.0
	if x.schedArrEpoch.Valid {
		ourDelay = capv((x.ourP50-x.schedArrEpoch.V)/1000, 1800)
	}
	indep := 0.0
	if x.independentP50.Valid && x.schedArrEpoch.Valid {
		indep = capv((x.independentP50.V-x.schedArrEpoch.V)/1000, 1800)
	}
	hour := core.RomeHourOr12(x.generatedAt)
	peak := 0.0
	if (hour >= 7 && hour < 9) || (hour >= 16 && hour < 19) {
		peak = 1
	}
	anchorActual, anchorNone := 0.0, 0.0
	if x.anchorKind.Valid && (x.anchorKind.V == "actual_dep" || x.anchorKind.V == "actual_arr") {
		anchorActual = 1
	}
	if !x.anchorKind.Valid {
		anchorNone = 1
	}
	return []float64{
		1,
		math.Log1p(horizon) / 8,
		opDelay / 600,
		ourDelay / 600,
		indep / 600,
		x.operatorWeight,
		x.statsCoverage,
		math.Log1p(x.remainingSegments) / 3,
		capv(x.corridorAdjustSec, 600) / 300,
		anchorActual,
		anchorNone,
		hourSinCos[hour][0],
		hourSinCos[hour][1],
		peak,
		capv(x.originDepDelay.Or(0), 1800) / 600,
		capv(x.trainHistoryDelay.Or(0), 1800) / 600,
		capv(x.networkDelay.Or(0), 900) / 300,
		capv(x.operatorEtaDrift.Or(0), 600) / 300,
		math.Min(x.alertsRun.Or(0), 10) / 5,
		math.Min(x.alertsRoute.Or(0), 10) / 5,
		math.Min(x.precipMm.Or(0), 10) / 5,
		x.strikeActive.Or(0),
		capv(x.eventHoursToStart.Or(24), 24) / 24,
		x.holiday.Or(0),
		capv(x.upstreamMaxDelay.Or(0), 1800) / 600,
		math.Min(x.upstreamDelayed.Or(0), 10) / 5,
		capv(x.routeEncSec.Or(0), 600) / 300,
		capv(x.etaAccelSec.Or(0), 1200) / 600,
		capv(x.delaySourceSpread.Or(0), 1800) / 600,
	}
}

func dot(a, b []float64) float64 {
	s := 0.0
	for i := range a {
		bv := math.NaN() // b[i] undefined → NaN, like JS
		if i < len(b) {
			bv = b[i]
		}
		s += a[i] * bv
	}
	return s
}

type corrected struct{ p10, p50, p90, correctionSec float64 }

// applyResidual is model.ts applyResidual.
func applyResidual(m *residualModel, x featureInput, p10, p50, p90 float64) corrected {
	row := featureRow(x)
	var corr float64
	if m.Method == "gbm" && m.GBM != nil {
		corr = predictGBM(m.GBM, row)
	} else {
		corr = dot(m.Ridge, row)
	}
	newP50 := p50 + corr*1000
	if m.Stack != nil && m.Stack.GBM != nil && x.schedArrEpoch.Valid {
		si := x
		si.ourP50 = x.operatorEtaEpoch.Or(x.ourP50)
		if x.operatorEtaEpoch.Valid {
			si.independentP50 = x.operatorEtaEpoch
		}
		final := predictGBM(m.Stack.GBM, featureRow(si))
		stopEst := x.schedArrEpoch.V + final*1000
		newP50 = m.Stack.Weight*newP50 + (1-m.Stack.Weight)*stopEst
	}
	var off10, off90 float64
	if len(m.Conformal) > 0 {
		horizon := 1800.0
		if x.schedArrEpoch.Valid {
			horizon = math.Max(0, (x.schedArrEpoch.V-x.generatedAt)/1000)
		}
		b := m.Conformal[len(m.Conformal)-1]
		for _, cb := range m.Conformal {
			if horizon <= cb.MaxHorizonSec {
				b = cb
				break
			}
		}
		off10, off90 = -b.OffsetSec*1000, b.OffsetSec*1000
	} else {
		off10, off90 = dot(m.Pin10, row)*1000, dot(m.Pin90, row)*1000
	}
	return corrected{
		p10:           newP50 + math.Min(off10, -30_000),
		p90:           newP50 + math.Max(off90, 30_000),
		p50:           newP50,
		correctionSec: core.JSRound((newP50 - p50) / 1000),
	}
}
