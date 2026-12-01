package providers

import "github.com/berry-13/treno/collector-go/internal/core"

// StopEvent is types.ts ProviderStopEvent.
type StopEvent struct {
	StopID, StopName               core.NullS
	StopSequence                   core.NullF
	SchedArrEpoch, SchedDepEpoch   core.NullF
	OpPredArrEpoch, OpPredDepEpoch core.NullF
	ActualArrEpoch, ActualDepEpoch core.NullF
	ArrDelaySec, DepDelaySec       core.NullF
	Platform                       core.NullS
	PlatformIsActual               core.NullB
	Cancelled                      core.NullB
}

// Snapshot is types.ts ProviderTrainSnapshot.
type Snapshot struct {
	Source, SourceKey, ServiceDate, TrainNumber string
	Operator                                    core.NullS
	OriginStopID, DestinationStopID             core.NullS
	OriginStopName, DestinationStopName         core.NullS
	SchedDepSec, SchedArrSec                    core.NullF
	DelaySeconds                                core.NullF
	Status                                      core.NullS
	HasLiveInfo                                 core.NullB
	LastLocationID, LastLocationName            core.NullS
	ObservedAt                                  core.NullF
	Cancelled                                   core.NullB
	Crowding                                    core.NullF
	CrowdingLabel                               core.NullS
	Alerts                                      []any
	Stops                                       []StopEvent
}

// JSON renders the snapshot in the TypeScript object-literal key order (used
// by the equivalence fixtures to compare against Node's JSON.stringify).
func (s *Snapshot) JSON() core.Obj {
	stops := make([]any, len(s.Stops))
	for i, x := range s.Stops {
		stops[i] = core.Obj{
			{K: "stopId", V: x.StopID}, {K: "stopName", V: x.StopName}, {K: "stopSequence", V: x.StopSequence},
			{K: "schedArrEpoch", V: x.SchedArrEpoch}, {K: "schedDepEpoch", V: x.SchedDepEpoch},
			{K: "opPredArrEpoch", V: x.OpPredArrEpoch}, {K: "opPredDepEpoch", V: x.OpPredDepEpoch},
			{K: "actualArrEpoch", V: x.ActualArrEpoch}, {K: "actualDepEpoch", V: x.ActualDepEpoch},
			{K: "arrDelaySec", V: x.ArrDelaySec}, {K: "depDelaySec", V: x.DepDelaySec},
			{K: "platform", V: x.Platform}, {K: "platformIsActual", V: x.PlatformIsActual.Any()},
			{K: "cancelled", V: x.Cancelled.Any()},
		}
	}
	alerts := s.Alerts
	if alerts == nil {
		alerts = []any{}
	}
	return core.Obj{
		{K: "source", V: s.Source}, {K: "sourceKey", V: s.SourceKey}, {K: "serviceDate", V: s.ServiceDate},
		{K: "trainNumber", V: s.TrainNumber}, {K: "operator", V: s.Operator},
		{K: "originStopId", V: s.OriginStopID}, {K: "destinationStopId", V: s.DestinationStopID},
		{K: "originStopName", V: s.OriginStopName}, {K: "destinationStopName", V: s.DestinationStopName},
		{K: "schedDepSec", V: s.SchedDepSec}, {K: "schedArrSec", V: s.SchedArrSec},
		{K: "delaySeconds", V: s.DelaySeconds}, {K: "status", V: s.Status},
		{K: "hasLiveInfo", V: s.HasLiveInfo.Any()}, {K: "lastLocationId", V: s.LastLocationID},
		{K: "lastLocationName", V: s.LastLocationName}, {K: "observedAt", V: s.ObservedAt},
		{K: "cancelled", V: s.Cancelled.Any()}, {K: "crowding", V: s.Crowding},
		{K: "crowdingLabel", V: s.CrowdingLabel}, {K: "alerts", V: alerts}, {K: "stops", V: stops},
	}
}
