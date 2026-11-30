package providers

import (
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

const (
	VtSource        = "viaggiatreno"
	VtBase          = "http://www.viaggiatreno.it/infomobilita/resteasy/viaggiatreno"
	VtParserVersion = "vt-v1"
)

func vtStr(v any) core.NullS {
	s, ok := v.(string)
	if !ok {
		return core.NullS{}
	}
	t := strings.TrimFunc(s, func(r rune) bool { return isJSWS(r) })
	if t == "" || t == "--" || t == "0" {
		return core.NullS{}
	}
	return core.S(s)
}

func isJSWS(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func vtNum(v any) core.NullF {
	switch t := v.(type) {
	case float64:
		if finite(t) {
			return core.F64(t)
		}
	case string:
		if strings.TrimFunc(t, isJSWS) != "" {
			if n := core.StringToNumber(t); finite(n) {
				return core.F64(n)
			}
		}
	}
	return core.NullF{}
}

func vtEpoch(v any) core.NullF {
	n := vtNum(v)
	if !n.Valid || n.V <= 0 {
		return core.NullF{}
	}
	if n.V > 1e12 {
		return n
	}
	if n.V > 1e9 {
		return core.F64(n.V * 1000)
	}
	return core.NullF{}
}

// VtTrainRef is vt.ts VtTrainRef.
type VtTrainRef struct {
	TrainNumber      string
	OriginCode       string
	DepartureEpochMs float64 // Rome midnight of the service date
	Label            core.NullS
}

// ParseVtAutocomplete is the line parser inside vt.ts vtAutocomplete.
func ParseVtAutocomplete(text string) []VtTrainRef {
	var refs []VtTrainRef
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimFunc(line, isJSWS)
		if trimmed == "" {
			continue
		}
		bar := strings.Index(trimmed, "|")
		if bar < 0 {
			continue
		}
		key := trimmed[bar+1:]
		segs := strings.Split(key, "-")
		if len(segs) < 3 {
			continue
		}
		dep := vtEpoch(segs[len(segs)-1])
		origin := segs[len(segs)-2]
		number := strings.Join(segs[:len(segs)-2], "-")
		if !dep.Valid || origin == "" || number == "" {
			continue
		}
		refs = append(refs, VtTrainRef{TrainNumber: number, OriginCode: origin, DepartureEpochMs: dep.V, Label: core.S(trimmed[:bar])})
	}
	return refs
}

// VtAutocomplete is vt.ts vtAutocomplete.
func VtAutocomplete(trainNumber, userAgent string) ([]VtTrainRef, FetchResult) {
	return VtAutocompleteAfter(nil, trainNumber, userAgent)
}

// VtAutocompleteAfter is VtAutocomplete with a pre-queued gate slot.
func VtAutocompleteAfter(w *Waiter, trainNumber, userAgent string) ([]VtTrainRef, FetchResult) {
	u := VtBase + "/cercaNumeroTrenoTrenoAutocomplete/" + core.EncodeURIComponent(trainNumber)
	res := PoliteFetch(u, PoliteOptions{Source: VtSource, UserAgent: userAgent, Pre: w})
	var refs []VtTrainRef
	if res.OK {
		refs = ParseVtAutocomplete(res.Text)
	}
	return refs, res
}

// VtSourceKey is vt.ts vtSourceKey.
func VtSourceKey(ref VtTrainRef) string {
	return ref.TrainNumber + "|" + ref.OriginCode + "|" + core.FormatNumber(ref.DepartureEpochMs)
}

func mulDelay(n core.NullF) core.NullF {
	if !n.Valid {
		return n
	}
	return core.F64(core.JSRound(n.V * 60))
}

// ParseVtTrain is vt.ts parseVtTrain.
func ParseVtTrain(raw string, ref VtTrainRef) (snap *Snapshot, err error) {
	defer func() {
		if r := recover(); r != nil {
			if te, ok := r.(typeError); ok {
				snap, err = nil, te
				return
			}
			panic(r)
		}
	}()
	j, perr := core.ParseJSON(raw)
	if perr != nil {
		return nil, nil
	}
	switch j.(type) {
	case core.Obj, []any:
	default:
		return nil, nil
	}
	t := j
	fermate, _ := prop(t, "fermate").([]any)
	serviceDate := core.RomeYmd(int64(ref.DepartureEpochMs))
	topDelayMin := vtNum(prop(t, "ritardo"))
	delaySec := mulDelay(topDelayMin)
	stops := make([]StopEvent, 0, len(fermate))
	for _, f := range fermate {
		partTeor := vtEpoch(prop(f, "partenza_teorica"))
		arrTeor := vtEpoch(prop(f, "arrivo_teorico"))
		programmata := vtEpoch(prop(f, "programmata"))
		partReale := vtEpoch(prop(f, "partenzaReale"))
		arrReale := vtEpoch(prop(f, "arrivoReale"))
		ritPart := vtNum(prop(f, "ritardoPartenza"))
		ritArr := vtNum(prop(f, "ritardoArrivo"))
		opPredDep := partReale
		if !opPredDep.Valid && partTeor.Valid && delaySec.Valid {
			opPredDep = core.F64(partTeor.V + delaySec.V*1000)
		}
		opPredArr := arrReale
		if !opPredArr.Valid && arrTeor.Valid && delaySec.Valid {
			opPredArr = core.F64(arrTeor.V + delaySec.V*1000)
		}
		platformActual := core.CoalesceS(vtStr(prop(f, "binarioEffettivoPartenzaCodice")), vtStr(prop(f, "binarioEffettivoArrivoCodice")))
		platformSched := core.CoalesceS(vtStr(prop(f, "binarioProgrammatoPartenzaCodice")), vtStr(prop(f, "binarioProgrammatoArrivoCodice")))
		seq := vtNum(prop(f, "progressivo"))
		var stopSeq core.NullF
		if seq.Valid {
			stopSeq = core.F64(core.JSRound(seq.V))
		}
		stops = append(stops, StopEvent{
			StopID:           vtStr(prop(f, "id")),
			StopName:         vtStr(prop(f, "stazione")),
			StopSequence:     stopSeq,
			SchedArrEpoch:    core.Coalesce(arrTeor, programmata),
			SchedDepEpoch:    core.Coalesce(partTeor, programmata),
			OpPredArrEpoch:   opPredArr,
			OpPredDepEpoch:   opPredDep,
			ActualArrEpoch:   arrReale,
			ActualDepEpoch:   partReale,
			ArrDelaySec:      mulDelay(ritArr),
			DepDelaySec:      mulDelay(ritPart),
			Platform:         core.CoalesceS(platformActual, platformSched),
			PlatformIsActual: core.B(platformActual.Valid),
			Cancelled:        core.NullB{},
		})
	}
	var first, last *StopEvent
	if len(stops) > 0 {
		first, last = &stops[0], &stops[len(stops)-1]
	}
	var schedDepSec, schedArrSec core.NullF
	if first != nil && first.SchedDepEpoch.Valid {
		schedDepSec = core.F64(core.JSRound((first.SchedDepEpoch.V - ref.DepartureEpochMs) / 1000))
	}
	if last != nil && last.SchedArrEpoch.Valid {
		schedArrSec = core.F64(core.JSRound((last.SchedArrEpoch.V - ref.DepartureEpochMs) / 1000))
	}
	origin := vtStr(prop(t, "codLocOrig"))
	if !origin.Valid {
		if first != nil && first.StopID.Valid {
			origin = first.StopID
		} else {
			origin = core.S(ref.OriginCode)
		}
	}
	var dest, originName, destName core.NullS
	if last != nil {
		dest, destName = last.StopID, last.StopName
	}
	if first != nil {
		originName = first.StopName
	}
	var cancelled core.NullB
	if a, ok := prop(t, "fermateSoppresse").([]any); ok && len(a) > 0 {
		cancelled = core.B(true)
	}
	alerts, _ := prop(t, "compRitardo").([]any)
	if alerts == nil {
		alerts = []any{}
	}
	return &Snapshot{
		Source:              VtSource,
		SourceKey:           VtSourceKey(ref),
		ServiceDate:         serviceDate,
		TrainNumber:         ref.TrainNumber,
		Operator:            core.S("RFI"),
		OriginStopID:        origin,
		DestinationStopID:   dest,
		OriginStopName:      originName,
		DestinationStopName: destName,
		SchedDepSec:         schedDepSec,
		SchedArrSec:         schedArrSec,
		DelaySeconds:        delaySec,
		Status:              vtStr(prop(t, "tipoTreno")),
		HasLiveInfo:         core.B(!isNullish(prop(t, "oraUltimoRilevamento"))),
		LastLocationID:      vtStr(prop(t, "idStazioneUltimoRilevamento")),
		LastLocationName:    vtStr(prop(t, "stazioneUltimoRilevamento")),
		ObservedAt:          vtEpoch(prop(t, "oraUltimoRilevamento")),
		Cancelled:           cancelled,
		Crowding:            core.NullF{},
		CrowdingLabel:       core.NullS{},
		Alerts:              alerts,
		Stops:               stops,
	}, nil
}

// VtRelevantHash is vt.ts vtRelevantHash.
func VtRelevantHash(s *Snapshot) string {
	stops := make([]any, len(s.Stops))
	for i, x := range s.Stops {
		stops[i] = []any{x.StopID, x.OpPredArrEpoch, x.OpPredDepEpoch, x.ActualArrEpoch, x.ActualDepEpoch, x.Platform}
	}
	rel := core.Obj{{K: "d", V: s.DelaySeconds}, {K: "st", V: s.Status}, {K: "loc", V: s.LastLocationID}, {K: "obs", V: s.ObservedAt}, {K: "stops", V: stops}}
	return sha256Hex(core.Stringify(rel))
}

// VtFetch is vt.ts VtFetch.
type VtFetch struct {
	Raw          string
	Result       FetchResult
	Snapshot     *Snapshot
	RelevantHash string
}

// FetchVtTrain is vt.ts fetchVtTrain.
func FetchVtTrain(ref VtTrainRef, userAgent string) (VtFetch, error) {
	return FetchVtTrainAfter(nil, ref, userAgent)
}

// FetchVtTrainAfter is FetchVtTrain with a pre-queued gate slot.
func FetchVtTrainAfter(w *Waiter, ref VtTrainRef, userAgent string) (VtFetch, error) {
	u := VtBase + "/andamentoTreno/" + core.EncodeURIComponent(ref.OriginCode) + "/" + core.EncodeURIComponent(ref.TrainNumber) + "/" + core.FormatNumber(ref.DepartureEpochMs)
	res := PoliteFetch(u, PoliteOptions{Source: VtSource, UserAgent: userAgent, Pre: w})
	out := VtFetch{Raw: res.Text, Result: res}
	if res.OK {
		s, err := ParseVtTrain(res.Text, ref)
		if err != nil {
			return out, err
		}
		out.Snapshot = s
	}
	if out.Snapshot != nil {
		out.RelevantHash = VtRelevantHash(out.Snapshot)
	}
	return out, nil
}
