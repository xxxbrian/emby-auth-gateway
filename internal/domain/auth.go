package domain

import "time"

type GatewayUser struct {
	ID              string
	Username        string
	SyntheticUserID string
	Enabled         bool
	AuthFingerprint string `json:"-"`
}

type Session struct {
	GatewayTokenHash string
	GatewayUserID    string
	GatewayUsername  string
	SyntheticUserID  string
	Client           string
	Device           string
	DeviceID         string
	Version          string
	RemoteIP         string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	RevokedAt        *time.Time
}

func (s *Session) Active(now time.Time) bool {
	if s == nil || s.RevokedAt != nil {
		return false
	}
	return s.ExpiresAt.IsZero() || now.Before(s.ExpiresAt)
}

type AuditLog struct {
	ID              string
	GatewayUserID   string
	SyntheticUserID string
	Event           string
	Message         string
	RemoteIP        string
	Method          string
	Path            string
	Status          int
	ErrorKind       string
	Direction       string
	// BytesTransferred is the number of response body bytes successfully written downstream.
	BytesTransferred  int64
	DurationMS        int
	UpstreamStatus    int
	ResponseCommitted bool
	CreatedAt         time.Time
}
