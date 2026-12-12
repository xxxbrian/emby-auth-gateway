package observe

// ClassifyRoute was removed: telemetry never read Event.RouteClass, so the
// only caller left was its own test. Route labels that matter are carried by
// the specific event kinds (KindAuthLogin, KindPlayback, ...) instead.

// StatusClassOf maps an HTTP status code to a low-cardinality class.
func StatusClassOf(status int) string {
	switch {
	case status <= 0:
		return Status0
	case status < 300:
		return Status2xx
	case status < 400:
		return Status3xx
	case status < 500:
		return Status4xx
	default:
		return Status5xx
	}
}
