package gateway

import "github.com/xxxbrian/emby-auth-gateway/internal/telemetry"

// MediaBufferControllerSnapshot adapts the controller's locked O(1) snapshot
// to the narrow telemetry provider contract.
func (s *Server) MediaBufferControllerSnapshot() telemetry.MediaBufferControllerSnapshot {
	if s == nil || s.mediaBuffer == nil {
		return telemetry.MediaBufferControllerSnapshot{}
	}
	snapshot := s.mediaBuffer.Snapshot()
	coverage := telemetry.ObservationComplete
	if snapshot.ObservedRequests < snapshot.ActiveRequests {
		coverage = telemetry.ObservationLimited
	}
	return telemetry.MediaBufferControllerSnapshot{
		Enabled:                  snapshot.Enabled,
		Available:                true,
		LiveCoverage:             coverage,
		HardBudgetBytes:          snapshot.HardBudget,
		AllocatedBytes:           snapshot.Allocated,
		OwnedBytes:               snapshot.Owned,
		FreeBytes:                snapshot.Free,
		UnallocatedOptionalBytes: snapshot.HardBudget - snapshot.Allocated,
		PrivateBaseBytes:         int64(snapshot.ActiveRequests) * mediaBufferChunkSize,
		ActiveRequests:           snapshot.ActiveRequests,
		BaseOnlyRequests:         snapshot.BaseOnlyRequests,
		IndebtedRequests:         snapshot.IndebtedRequests,
		RequestDebtBytes:         snapshot.RequestDebtBytes,
	}
}
