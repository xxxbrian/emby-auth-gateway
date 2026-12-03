package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func (s *Server) handleAuthenticate(w http.ResponseWriter, r *http.Request) {
	form, err := parseAuthenticateBody(w, r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	attempt := s.logins.reserve(form.Username, s.clientIP(r))
	if attempt == nil {
		s.auditLoginFailure(r.Context(), r, form.Username, "login blocked", http.StatusUnauthorized)
		s.emit(observe.Event{
			Kind:       observe.KindAuthLogin,
			Outcome:    observe.OutcomeDenied,
			RouteClass: observe.RouteAuth,
			Username:   form.Username,
		})
		http.Error(w, "failed to authenticate", http.StatusUnauthorized)
		return
	}
	defer attempt.settle(false)

	password := form.Pw
	if password == "" {
		password = form.Password
	}
	if form.Username == "" || password == "" {
		attempt.settle(false)
		s.auditLoginFailure(r.Context(), r, form.Username, "missing credentials", http.StatusBadRequest)
		s.emit(observe.Event{
			Kind:       observe.KindAuthLogin,
			Outcome:    observe.OutcomeError,
			RouteClass: observe.RouteAuth,
			Username:   form.Username,
		})
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	user, err := s.store.AuthenticateGatewayUser(ctx, form.Username, password)
	if err != nil && !errors.Is(err, ErrInvalidCredentials) {
		s.auditLoginFailure(ctx, r, form.Username, "authentication unavailable", http.StatusInternalServerError)
		s.emit(observe.Event{Kind: observe.KindAuthLogin, Outcome: observe.OutcomeError, RouteClass: observe.RouteAuth, Username: form.Username})
		http.Error(w, "authentication unavailable", http.StatusInternalServerError)
		return
	}
	failed := err != nil || user == nil || !user.Enabled
	attempt.settle(failed)
	if failed {
		s.rejectInvalidCredentials(w, r, form.Username)
		return
	}

	identity := ExtractClientIdentity(r)

	token, tokenHash, err := NewOpaqueToken()
	if err != nil {
		http.Error(w, "token generation failed", http.StatusInternalServerError)
		return
	}
	now := time.Now().UTC()
	session := &Session{
		GatewayTokenHash: tokenHash,
		GatewayUserID:    user.ID,
		GatewayUsername:  user.Username,
		SyntheticUserID:  user.SyntheticUserID,
		Client:           identity.Client,
		Device:           identity.Device,
		DeviceID:         identity.DeviceID,
		Version:          identity.Version,
		RemoteIP:         s.clientIP(r),
		CreatedAt:        now,
		ExpiresAt:        now.Add(defaultSessionTTL),
	}
	if err := s.store.SaveSession(ctx, session, user.AuthFingerprint); err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			s.rejectInvalidCredentials(w, r, form.Username)
			return
		}
		s.audit(ctx, AuditLog{GatewayUserID: user.ID, SyntheticUserID: user.SyntheticUserID, Event: "session_save_failure", Message: "session save failed", RemoteIP: s.clientIP(r), Method: r.Method, Path: r.URL.Path, Status: http.StatusInternalServerError})
		s.emit(observe.Event{
			Kind:       observe.KindAuthLogin,
			Outcome:    observe.OutcomeError,
			RouteClass: observe.RouteAuth,
			UserID:     user.ID,
			Username:   user.Username,
			Device:     identity.Device,
		})
		http.Error(w, "session save failed", http.StatusInternalServerError)
		return
	}
	s.audit(ctx, AuditLog{GatewayUserID: user.ID, SyntheticUserID: user.SyntheticUserID, Event: "login_success", Message: "login succeeded", RemoteIP: s.clientIP(r), Method: r.Method, Path: r.URL.Path, Status: http.StatusOK})
	s.emit(observe.Event{
		Kind:       observe.KindAuthLogin,
		Outcome:    observe.OutcomeOK,
		RouteClass: observe.RouteAuth,
		UserID:     user.ID,
		Username:   user.Username,
		SessionID:  tokenHash,
		Device:     identity.Device,
	})

	w.Header().Set("Cache-Control", "no-store")
	s.setResourceCookie(w, token, session.ExpiresAt)
	writeJSON(w, http.StatusOK, authenticationResultDTO(*user, session, token, s.cfg.GatewayServerID))
}

func (s *Server) rejectInvalidCredentials(w http.ResponseWriter, r *http.Request, username string) {
	s.auditLoginFailure(r.Context(), r, username, "invalid credentials", http.StatusUnauthorized)
	s.emit(observe.Event{Kind: observe.KindAuthLogin, Outcome: observe.OutcomeDenied, RouteClass: observe.RouteAuth, Username: username})
	http.Error(w, "failed to authenticate", http.StatusUnauthorized)
}

type authenticateForm struct {
	Username string `json:"Username"`
	Pw       string `json:"Pw"`
	Password string `json:"Password"`
}

func parseAuthenticateBody(w http.ResponseWriter, r *http.Request) (authenticateForm, error) {
	var form authenticateForm
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		return form, err
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return form, err
		}
		form.Username = values.Get("Username")
		form.Pw = values.Get("Pw")
		form.Password = values.Get("Password")
		return form, nil
	}
	return form, json.Unmarshal(body, &form)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, rel string) {
	token := ExtractToken(r)
	session, status := s.activeSession(w, r, token)
	if status != http.StatusOK {
		s.audit(r.Context(), AuditLog{Event: "logout_failure", Message: "session unavailable", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: status})
		return
	}
	if err := s.store.RevokeSession(r.Context(), HashToken(token)); err != nil {
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "logout_failure", Message: "session revoke failed", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusInternalServerError})
		http.Error(w, "session revoke failed", http.StatusInternalServerError)
		return
	}
	if resourceCookieMatches(r, token) {
		s.clearResourceCookie(w)
	}
	s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "logout_success", Message: "logout succeeded", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusOK})
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handlePublicUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListPublicUsers(r.Context())
	if err != nil {
		http.Error(w, "users unavailable", http.StatusInternalServerError)
		return
	}
	items := make([]map[string]any, 0, len(users))
	for _, user := range users {
		if !user.Enabled {
			continue
		}
		items = append(items, userDTO(user, s.cfg.GatewayServerID))
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handlePublicSystemInfo(w http.ResponseWriter, r *http.Request) {
	base := s.gatewayBaseForRequest(r)
	version := s.publicSystemInfoVersion(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":              s.cfg.GatewayServerID,
		"ServerId":        s.cfg.GatewayServerID,
		"ServerName":      "Emby Gateway",
		"Version":         version,
		"LocalAddress":    base,
		"WanAddress":      base,
		"RemoteAddresses": []string{base},
		"LocalAddresses":  []string{base},
	})
}

func (s *Server) publicSystemInfoVersion(ctx context.Context) string {
	runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return defaultBackendServerVersion
	}
	if version := strings.TrimSpace(runtime.Source.ServerVersion); version != "" {
		return version
	}
	if err := s.RefreshUpstreamServerInfo(ctx); err != nil {
		return defaultBackendServerVersion
	}
	runtime, err = s.store.LoadDefaultUpstreamRuntime(ctx)
	if err == nil && strings.TrimSpace(runtime.Source.ServerVersion) != "" {
		return strings.TrimSpace(runtime.Source.ServerVersion)
	}
	return defaultBackendServerVersion
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Emby Server is running"))
}

// handleBrandingConfiguration serves the anonymous Emby web branding JSON shim.
// Body is exactly "{}" with no trailing newline.
func (s *Server) handleBrandingConfiguration(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
}

// handleBrandingCSS serves the anonymous Emby web branding CSS shim.
func (s *Server) handleBrandingCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleCurrentUser(w http.ResponseWriter, r *http.Request, rel string) {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	token := ExtractToken(r)
	session, status := s.activeSession(w, r, token)
	if status != http.StatusOK {
		return
	}
	if err := s.guardProxyQueryCredentials(r.Context(), r.URL.RawQuery, token); err != nil {
		writeCredentialQueryError(w, err)
		return
	}
	requestedID := parts[1]
	if !strings.EqualFold(requestedID, "Me") && requestedID != session.SyntheticUserID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	applyPersonalizedCachePolicy(w.Header(), resourceRouteNone)
	writeJSON(w, http.StatusOK, privateUserDTO(session.GatewayUsername, session.SyntheticUserID, s.cfg.GatewayServerID))
}

func (s *Server) activeSession(w http.ResponseWriter, r *http.Request, token string) (*Session, int) {
	if token == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, http.StatusUnauthorized
	}
	session, err := s.store.FindSessionByTokenHash(r.Context(), HashToken(token))
	if err != nil && !errors.Is(err, ErrNotFound) {
		http.Error(w, "session unavailable", http.StatusInternalServerError)
		return nil, http.StatusInternalServerError
	}
	if err != nil || !session.Active(time.Now().UTC()) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, http.StatusUnauthorized
	}
	s.noteSession(session)
	return session, http.StatusOK
}

func (s *Server) auditLoginFailure(ctx context.Context, r *http.Request, username, message string, status int) {
	entry := AuditLog{Event: "login_failure", Message: message, RemoteIP: s.clientIP(r), Method: r.Method, Path: r.URL.Path, Status: status}
	if strings.TrimSpace(username) != "" {
		if user, err := s.store.FindGatewayUserByUsername(ctx, username); err == nil && user != nil {
			entry.GatewayUserID = user.ID
			entry.SyntheticUserID = user.SyntheticUserID
		}
	}
	s.audit(ctx, entry)
}

func userDTO(user GatewayUser, serverID string) map[string]any {
	return map[string]any{
		"Name":                  user.Username,
		"ServerId":              serverID,
		"ServerName":            "Emby Gateway",
		"Id":                    user.SyntheticUserID,
		"HasPassword":           true,
		"HasConfiguredPassword": true,
		"EnableAutoLogin":       false,
	}
}

func authenticationResultDTO(user GatewayUser, session *Session, token, serverID string) map[string]any {
	userObj := privateUserDTO(user.Username, user.SyntheticUserID, serverID)
	sessionInfo := map[string]any{
		"ServerId":           serverID,
		"UserId":             user.SyntheticUserID,
		"UserName":           user.Username,
		"Client":             session.Client,
		"DeviceName":         session.Device,
		"DeviceId":           session.DeviceID,
		"ApplicationVersion": session.Version,
		"SupportedCommands":  []any{},
		"PlayableMediaTypes": []any{},
		"AdditionalUsers":    []any{},
	}
	return map[string]any{
		"AccessToken": token,
		"ServerId":    serverID,
		"User":        userObj,
		"SessionInfo": sessionInfo,
	}
}

func privateUserDTO(username, syntheticID, serverID string) map[string]any {
	userObj := userDTO(GatewayUser{Username: username, SyntheticUserID: syntheticID}, serverID)
	userObj["Configuration"] = map[string]any{
		"PlayDefaultAudioTrack":      true,
		"SubtitleMode":               "Smart",
		"RememberAudioSelections":    true,
		"RememberSubtitleSelections": true,
		"EnableNextEpisodeAutoPlay":  true,
		"HidePlayedInLatest":         true,
		"HidePlayedInMoreLikeThis":   false,
		"HidePlayedInSuggestions":    false,
		"EnableLocalPassword":        false,
		"DisplayMissingEpisodes":     false,
		"ResumeRewindSeconds":        0,
		"OrderedViews":               []any{},
		"LatestItemsExcludes":        []any{},
		"MyMediaExcludes":            []any{},
	}
	userObj["Policy"] = map[string]any{
		"IsAdministrator":                  false,
		"IsHidden":                         false,
		"IsDisabled":                       false,
		"EnableUserPreferenceAccess":       true,
		"EnableRemoteControlOfOtherUsers":  false,
		"EnableSharedDeviceControl":        false,
		"EnableRemoteAccess":               true,
		"EnableMediaPlayback":              true,
		"EnableAudioPlaybackTranscoding":   true,
		"EnableVideoPlaybackTranscoding":   true,
		"EnablePlaybackRemuxing":           true,
		"EnableContentDownloading":         true,
		"EnableLiveTvAccess":               false,
		"EnableLiveTvManagement":           false,
		"EnableUserCreatedContent":         false,
		"EnableCollectionManagement":       false,
		"EnableSubtitleManagement":         false,
		"EnableContentDeletion":            false,
		"EnablePublicSharing":              false,
		"EnableContentDeletionFromFolders": []any{},
		"RestrictedFeatures":               []any{},
		"EnableMediaConversion":            false,
		"EnableAllChannels":                true,
		"EnableAllFolders":                 true,
		"EnableAllDevices":                 true,
		"BlockedTags":                      []any{},
		"AccessSchedules":                  []any{},
		"BlockUnratedItems":                []any{},
		"EnabledChannels":                  []any{},
		"EnabledFolders":                   []any{},
		"EnabledDevices":                   []any{},
	}
	return userObj
}

func isSingleUserPath(rel string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	return len(parts) == 2 && strings.EqualFold(parts[0], "Users") && !strings.EqualFold(parts[1], "Public")
}
