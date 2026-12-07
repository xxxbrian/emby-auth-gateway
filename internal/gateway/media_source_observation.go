package gateway

import "context"

// localMediaSource reads the pinned source without performing authentication or
// network requests. It is only used at local playback-report capture, never in
// media copy operations or under a controller/queue lock.
func (s *Server) localMediaSource(ctx context.Context) string {
	runtime, err := s.upstream.LoadDefaultUpstreamRuntime(ctx)
	if err != nil || runtime == nil {
		return ""
	}
	return MediaSourceRef(runtime.Source.ServerID, runtime.Source.BackendUserID)
}
