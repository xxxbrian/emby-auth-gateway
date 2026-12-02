package history

import (
	"fmt"
	"strings"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

// A problem stream is one an operator should look at: a failure caused by
// Emby or the gateway, or a stall a viewer could notice (one continuous wait
// past its ADR 0003 threshold). Client disconnects and slow clients are
// normal playback behaviour. The recorder persists only problem streams and
// the stream query filters with the same definition, both built from the
// tables below.

// benignStreamOutcomes are completions that are not failures by themselves.
var benignStreamOutcomes = []telemetry.MediaBufferOutcome{
	telemetry.OutcomeSuccess, telemetry.OutcomeCanceled, telemetry.OutcomeDownstreamError,
}

// problemWaits are the wait conditions a viewer notices once one continuous
// wait reaches its threshold. The condition name is also the waits JSON key.
var problemWaits = []struct {
	cond telemetry.MediaBufferWaitCondition
	max  func(telemetry.MediaBufferWaits) int64
}{
	{telemetry.WaitUpstreamStall, func(w telemetry.MediaBufferWaits) int64 { return w.UpstreamStall.MaxMS }},
	{telemetry.WaitConsumerStarvation, func(w telemetry.MediaBufferWaits) int64 { return w.ConsumerStarvation.MaxMS }},
	{telemetry.WaitPoolContention, func(w telemetry.MediaBufferWaits) int64 { return w.PoolContention.MaxMS }},
	{telemetry.WaitCloseJoinStall, func(w telemetry.MediaBufferWaits) int64 { return w.CloseJoinStall.MaxMS }},
}

func problemWaitThresholdMS(c telemetry.MediaBufferWaitCondition) int64 {
	return telemetry.MediaBufferConditionThreshold(c).Milliseconds()
}

// isProblemStream is the Go form of problemStreams.
func isProblemStream(c telemetry.MediaBufferCompletionDTO) bool {
	if c.InvariantObserved {
		return true
	}
	benign := false
	for _, o := range benignStreamOutcomes {
		if c.Outcome == o {
			benign = true
			break
		}
	}
	if !benign {
		return true
	}
	for _, w := range problemWaits {
		if w.max(c.WaitsMS) >= problemWaitThresholdMS(w.cond) {
			return true
		}
	}
	return false
}

// problemStreams is the SQL form of isProblemStream over media_streams.
var problemStreams = func() string {
	outcomes := make([]string, len(benignStreamOutcomes))
	for i, o := range benignStreamOutcomes {
		outcomes[i] = "'" + string(o) + "'"
	}
	parts := []string{"invariant_observed = TRUE", "outcome NOT IN (" + strings.Join(outcomes, ", ") + ")"}
	for _, w := range problemWaits {
		parts = append(parts, fmt.Sprintf("coalesce(json_extract(waits, '$.%s.max'), 0) >= %d", w.cond, problemWaitThresholdMS(w.cond)))
	}
	return "(" + strings.Join(parts, "\n\tOR ") + ")"
}()
