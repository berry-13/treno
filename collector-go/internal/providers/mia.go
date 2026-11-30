package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strings"

	"github.com/berry-13/treno/collector-go/internal/core"
)

const (
	MiaSource        = "mia"
	MiaBase          = "https://admin.trenord.it/store-management-api/mia"
	MiaParserVersion = "mia-v1"
)

// MiaFetch is mia.ts MiaFetch.
type MiaFetch struct {
	Raw          string
	Result       FetchResult
	Snapshot     *Snapshot
	RelevantHash string
}

func miaStr(v any) core.NullS {
	if s, ok := v.(string); ok && s != "" {
		return core.S(s)
	}
	return core.NullS{}
}

func miaNum(v any) core.NullF {
	if f, ok := v.(float64); ok && finite(f) {
		return core.F64(f)
	}
	return core.NullF{}
}

func jsBool(v any) core.NullB {
	if b, ok := v.(bool); ok {
		return core.B(b)
	}
	return core.NullB{}
}

func localHmsNearEpoch(serviceDate string, hms core.NullS, ref core.NullF) core.NullF {
	sec := core.HmsToSeconds(hms)
	if !sec.Valid {
		return core.NullF{}
	}
	naive := core.RomeWallToEpoch(serviceDate, sec.V)
	if !ref.Valid {
		return core.F64(naive)
	}
	if naive < ref.V-12*3600_000 {
		return core.F64(naive + 24*3600_000)
	}
	if naive > ref.V+12*3600_000 {
		return core.F64(naive - 24*3600_000)
	}
	return core.F64(naive)
}

func roundMul60(n core.NullF) core.NullF {
	if !n.Valid {
		return n
	}
	return core.F64(core.JSRound(n.V * 60))
}

// ParseMiaTrain is mia.ts parseMiaTrain. A TypeError the TS would throw
// (null journey/leg/pass entry) is returned as err.
func ParseMiaTrain(raw string) (snap *Snapshot, err error) {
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
	arr, ok := j.([]any)
	if !ok || len(arr) == 0 {
		return nil, nil
	}
	journey := arr[0]
	list, ok := prop(journey, "journey_list").([]any)
	if !ok || len(list) == 0 {
		return nil, nil
	}
	leg := list[0]
	train := orEmpty(prop(leg, "train"))
	passList, _ := prop(leg, "pass_list").([]any)

	dateRaw := miaStr(prop(journey, "date"))
	if !dateRaw.Valid {
		return nil, nil
	}
	d := dateRaw.V
	serviceDate := core.Slice16(d, 0, 4) + "-" + core.Slice16(d, 4, 6) + "-" + core.Slice16(d, 6, 8)

	depStation := orEmpty(prop(journey, "dep_station"))
	arrStation := orEmpty(prop(journey, "arr_station"))
	trainNumber := core.CoalesceS(miaStr(prop(train, "train_id")), miaStr(prop(train, "train_name")))
	if !trainNumber.Valid {
		return nil, nil
	}
	delayMin := miaNum(prop(train, "delay"))
	stops := make([]StopEvent, 0, len(passList))
	for idx, p := range passList {
		station := orEmpty(prop(p, "station"))
		actual := orEmpty(prop(p, "actual_data"))
		arrIso := miaStr(prop(p, "arr_date_time"))
		depIso := miaStr(prop(p, "dep_date_time"))
		a := math.NaN()
		if arrIso.Valid {
			a = core.DateParse(arrIso.V)
		}
		refEpoch := a
		if !core.Truthy(a) {
			refEpoch = math.NaN()
			if depIso.Valid {
				refEpoch = core.DateParse(depIso.V)
			}
		}
		var ref core.NullF
		if finite(refEpoch) {
			ref = core.F64(refEpoch)
		}
		schedArr := localHmsNearEpoch(serviceDate, miaStr(prop(p, "arr_time")), core.NullF{})
		if arrIso.Valid && finite(core.DateParse(arrIso.V)) {
			schedArr = core.F64(core.DateParse(arrIso.V))
		}
		schedDep := localHmsNearEpoch(serviceDate, miaStr(prop(p, "dep_time")), core.NullF{})
		if depIso.Valid && finite(core.DateParse(depIso.V)) {
			schedDep = core.F64(core.DateParse(depIso.V))
		}
		stops = append(stops, StopEvent{
			StopID:           miaStr(prop(station, "station_id")),
			StopName:         miaStr(prop(station, "station_ori_name")),
			StopSequence:     core.F64(float64(idx + 1)),
			SchedArrEpoch:    schedArr,
			SchedDepEpoch:    schedDep,
			OpPredArrEpoch:   localHmsNearEpoch(serviceDate, miaStr(prop(actual, "arr_estimated_time")), ref),
			OpPredDepEpoch:   localHmsNearEpoch(serviceDate, miaStr(prop(actual, "dep_estimated_time")), ref),
			ActualArrEpoch:   localHmsNearEpoch(serviceDate, miaStr(prop(actual, "arr_actual_time")), ref),
			ActualDepEpoch:   localHmsNearEpoch(serviceDate, miaStr(prop(actual, "dep_actual_time")), ref),
			ArrDelaySec:      roundMul60(miaNum(prop(actual, "arr_delay_actual"))),
			DepDelaySec:      roundMul60(miaNum(prop(actual, "dep_delay_actual"))),
			Platform:         miaStr(prop(p, "platform")),
			PlatformIsActual: jsBool(prop(p, "is_actual_platform")),
			Cancelled:        jsBool(prop(p, "cancelled")),
		})
	}
	var first, last *StopEvent
	if len(stops) > 0 {
		first, last = &stops[0], &stops[len(stops)-1]
	}
	actualTimeRaw := miaStr(prop(train, "actual_time"))
	var observedAt core.NullF
	if actualTimeRaw.Valid {
		if strings.Contains(actualTimeRaw.V, "T") && finite(core.DateParse(actualTimeRaw.V)) {
			observedAt = core.F64(core.DateParse(actualTimeRaw.V))
		} else {
			observedAt = localHmsNearEpoch(serviceDate, actualTimeRaw, core.NullF{})
		}
	}
	origin := miaStr(prop(depStation, "station_id"))
	if !origin.Valid && first != nil {
		origin = first.StopID
	}
	dest := miaStr(prop(arrStation, "station_id"))
	if !dest.Valid && last != nil {
		dest = last.StopID
	}
	schedDepSec := core.HmsToSeconds(miaStr(prop(journey, "dep_time")))
	if !schedDepSec.Valid && first != nil && first.SchedDepEpoch.Valid {
		schedDepSec = core.F64(schedEpochToSec(first.SchedDepEpoch.V, serviceDate))
	}
	schedArrSec := core.HmsToSeconds(miaStr(prop(journey, "arr_time")))
	if !schedArrSec.Valid && last != nil && last.SchedArrEpoch.Valid {
		schedArrSec = core.F64(schedEpochToSec(last.SchedArrEpoch.V, serviceDate))
	}
	var cancelled core.NullB
	if !isNullish(prop(train, "suppression_type")) {
		cancelled = core.B(true)
	} else {
		for _, s := range stops {
			if s.Cancelled.Valid && s.Cancelled.V {
				cancelled = core.B(true)
				break
			}
		}
	}
	alerts, _ := prop(train, "alerts").([]any)
	if alerts == nil {
		alerts = []any{}
	}
	op := miaStr(prop(train, "train_operator"))
	if !op.Valid {
		op = core.S("TRENORD")
	}
	return &Snapshot{
		Source:              MiaSource,
		SourceKey:           dateRaw.V + "|" + trainNumber.V,
		ServiceDate:         serviceDate,
		TrainNumber:         trainNumber.V,
		Operator:            op,
		OriginStopID:        origin,
		DestinationStopID:   dest,
		OriginStopName:      miaStr(prop(depStation, "station_ori_name")),
		DestinationStopName: miaStr(prop(arrStation, "station_ori_name")),
		SchedDepSec:         schedDepSec,
		SchedArrSec:         schedArrSec,
		DelaySeconds:        roundMul60(delayMin),
		Status:              miaStr(prop(train, "status")),
		HasLiveInfo:         jsBool(prop(train, "has_live_info")),
		LastLocationID:      miaStr(prop(train, "actual_station_mir")),
		LastLocationName:    miaStr(prop(train, "actual_station")),
		ObservedAt:          observedAt,
		Cancelled:           cancelled,
		Crowding:            miaNum(prop(train, "average_crowding")),
		CrowdingLabel:       miaStr(prop(train, "average_crowding_label")),
		Alerts:              alerts,
		Stops:               stops,
	}, nil
}

func schedEpochToSec(epoch float64, serviceDate string) float64 {
	midnight := core.RomeWallToEpoch(serviceDate, 0)
	return core.JSRound((epoch - midnight) / 1000)
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// MiaRelevantHash is mia.ts miaRelevantHash.
func MiaRelevantHash(s *Snapshot) string {
	stops := make([]any, len(s.Stops))
	for i, x := range s.Stops {
		stops[i] = []any{x.StopID, x.OpPredArrEpoch, x.OpPredDepEpoch, x.ActualArrEpoch, x.ActualDepEpoch, x.Platform, x.Cancelled.Any(), x.ArrDelaySec, x.DepDelaySec}
	}
	rel := core.Obj{{K: "d", V: s.DelaySeconds}, {K: "st", V: s.Status}, {K: "loc", V: s.LastLocationID}, {K: "obs", V: s.ObservedAt}, {K: "cr", V: s.Crowding}, {K: "stops", V: stops}}
	return sha256Hex(core.Stringify(rel))
}

// FetchMiaTrain is mia.ts fetchMiaTrain. A parse TypeError surfaces as err
// (the TS throws out of fetchMiaTrain into pollMia's catch).
func FetchMiaTrain(trainNumber, userAgent string) (MiaFetch, error) {
	return FetchMiaTrainAfter(nil, trainNumber, userAgent)
}

// FetchMiaTrainAfter is FetchMiaTrain with its first gate slot pre-queued.
func FetchMiaTrainAfter(w *Waiter, trainNumber, userAgent string) (MiaFetch, error) {
	u := MiaBase + "/train/" + core.EncodeURIComponent(trainNumber)
	res := PoliteFetch(u, PoliteOptions{Source: MiaSource, UserAgent: userAgent, ExtraHeaders: map[string]string{"accept": "*/*"}, Pre: w})
	out := MiaFetch{Raw: res.Text, Result: res}
	if res.OK {
		s, err := ParseMiaTrain(res.Text)
		if err != nil {
			return out, err
		}
		out.Snapshot = s
	}
	if out.Snapshot != nil {
		out.RelevantHash = MiaRelevantHash(out.Snapshot)
	}
	return out, nil
}
