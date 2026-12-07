package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

type MemoryStore struct {
	mu                 sync.RWMutex
	seq                uint64
	Users              map[string]MemoryUser
	Sessions           map[string]*domain.Session
	AuditLogs          []domain.AuditLog
	PathPolicies       []pathpolicy.Policy
	PlaybackStates     map[string]*domain.PlaybackState
	ItemChildCounts    map[string]domain.ItemChildCount
	DisplayPreferences map[string]*domain.DisplayPreference
	UpstreamSources    map[string]domain.UpstreamSource
	UpstreamEndpoints  map[string]domain.UpstreamEndpoint
	RouteRules         []routepolicy.Rule
}

type MemoryUser struct {
	domain.GatewayUser
	Password string
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		Users:              map[string]MemoryUser{},
		Sessions:           map[string]*domain.Session{},
		PlaybackStates:     map[string]*domain.PlaybackState{},
		ItemChildCounts:    map[string]domain.ItemChildCount{},
		DisplayPreferences: map[string]*domain.DisplayPreference{},
		UpstreamSources:    map[string]domain.UpstreamSource{},
		UpstreamEndpoints:  map[string]domain.UpstreamEndpoint{},
	}
}

func (m *MemoryStore) nextIDLocked() string {
	m.seq++
	return fmt.Sprintf("mem-%08d", m.seq)
}

func (m *MemoryStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*domain.UpstreamRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtime, _, err := loadMemoryDefaultUpstreamRuntime(m.UpstreamSources, m.UpstreamEndpoints)
	return runtime, err
}

// loadMemoryDefaultUpstreamRuntime requires the caller to hold m.mu. It does
// not acquire locks so CompareAndSwapUpstreamAuth can validate atomically.
func loadMemoryDefaultUpstreamRuntime(sources map[string]domain.UpstreamSource, endpoints map[string]domain.UpstreamEndpoint) (*domain.UpstreamRuntime, string, error) {
	if len(sources) == 0 && len(endpoints) == 0 {
		return nil, "", domain.ErrUpstreamNotFound
	}
	if len(sources) == 0 {
		return nil, "", fmt.Errorf("%w: endpoints without source", domain.ErrInvalidUpstreamTopology)
	}
	if len(sources) != 1 {
		return nil, "", fmt.Errorf("%w: expected one source", domain.ErrInvalidUpstreamTopology)
	}
	var source domain.UpstreamSource
	var sourceKey string
	for key, candidate := range sources {
		if key != candidate.ID {
			return nil, "", fmt.Errorf("%w: source map identity mismatch", domain.ErrInvalidUpstreamTopology)
		}
		source, sourceKey = candidate, key
	}
	var all domain.UpstreamEndpoints
	for key, endpoint := range endpoints {
		if key != endpoint.ID {
			return nil, "", fmt.Errorf("%w: endpoint map identity mismatch", domain.ErrInvalidUpstreamTopology)
		}
		if err := domain.ValidateUpstreamEndpoint(source.ID, endpoint); err != nil {
			return nil, "", err
		}
		if endpoint.WebSocketProbedAt != nil {
			t := *endpoint.WebSocketProbedAt
			endpoint.WebSocketProbedAt = &t
		}
		all = append(all, endpoint)
	}
	if err := domain.ValidateUpstreamEndpoints(source.ID, all); err != nil {
		return nil, "", err
	}
	runtime := &domain.UpstreamRuntime{Source: cloneUpstreamSource(source), Endpoints: all}
	if err := domain.ValidateUpstreamRuntime(*runtime); err != nil {
		return nil, "", err
	}
	return runtime, sourceKey, nil
}

func cloneUpstreamSource(source domain.UpstreamSource) domain.UpstreamSource {
	if source.VersionCheckedAt != nil {
		t := *source.VersionCheckedAt
		source.VersionCheckedAt = &t
	}
	if source.TokenUpdatedAt != nil {
		t := *source.TokenUpdatedAt
		source.TokenUpdatedAt = &t
	}
	if source.LastLoginAt != nil {
		t := *source.LastLoginAt
		source.LastLoginAt = &t
	}
	return source
}

func (m *MemoryStore) CompareAndSwapUpstreamAuth(ctx context.Context, update domain.UpstreamAuthUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := domain.ValidateUpstreamAuthUpdate(update); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	source, matched := m.UpstreamSources[update.SourceID]
	matched = matched && source.ID == update.SourceID && source.Key == "default" && source.AuthGenerationID == update.ExpectedGenerationID
	if !matched || update.ExpectedRuntime != nil {
		runtime, _, err := loadMemoryDefaultUpstreamRuntime(m.UpstreamSources, m.UpstreamEndpoints)
		if err != nil {
			return err
		}
		if runtime.Source.ID != update.SourceID {
			return domain.ErrUpstreamNotFound
		}
		if !matched || !runtime.MatchesAuthConfiguration(update.ExpectedRuntime) {
			return domain.ErrUpstreamAuthConflict
		}
	}
	authenticatedAt := update.AuthenticatedAt.UTC()
	source.AuthGenerationID = update.GenerationID
	source.ClientIdentity.DeviceID = update.DeviceID
	source.BackendUserID = update.BackendUserID
	source.BackendToken = update.BackendToken
	source.TokenUpdatedAt = &authenticatedAt
	source.LastLoginAt = &authenticatedAt
	source.LastLoginError = ""
	m.UpstreamSources[update.SourceID] = source
	return nil
}

func (m *MemoryStore) RecordUpstreamAuthFailure(ctx context.Context, expected *domain.UpstreamRuntime, attemptedAt time.Time, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected == nil || attemptedAt.IsZero() || message == "" {
		return domain.ErrBadRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, key, err := loadMemoryDefaultUpstreamRuntime(m.UpstreamSources, m.UpstreamEndpoints)
	if err != nil {
		return err
	}
	if current.Source.ID != expected.Source.ID {
		return domain.ErrUpstreamNotFound
	}
	if !current.MatchesAuthConfiguration(expected) {
		return domain.ErrUpstreamAuthConflict
	}
	at := attemptedAt.UTC().Truncate(time.Millisecond)
	if current.Source.LastLoginAt != nil && current.Source.LastLoginAt.After(at) {
		return domain.ErrUpstreamAuthConflict
	}
	source := current.Source
	source.LastLoginAt, source.LastLoginError = &at, message
	m.UpstreamSources[key] = source
	return nil
}

func (m *MemoryStore) UpdateUpstreamServerInfo(ctx context.Context, update domain.UpstreamServerInfoUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := domain.ValidateUpstreamServerInfoUpdate(update); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	source, matched := m.UpstreamSources[update.SourceID]
	matched = matched && source.ID == update.SourceID && source.Key == "default" && source.ServerID == update.ServerID
	if !matched {
		runtime, _, err := loadMemoryDefaultUpstreamRuntime(m.UpstreamSources, m.UpstreamEndpoints)
		if err != nil {
			return err
		}
		if runtime.Source.ID != update.SourceID {
			return domain.ErrUpstreamNotFound
		}
		return domain.ErrUpstreamServerInfoConflict
	}
	if update.ServerName != "" {
		source.ServerName = update.ServerName
	}
	if update.ServerVersion != "" {
		source.ServerVersion = update.ServerVersion
	}
	checkedAt := update.CheckedAt.UTC().Truncate(time.Millisecond)
	source.VersionCheckedAt = &checkedAt
	m.UpstreamSources[update.SourceID] = source
	return nil
}

func (m *MemoryStore) AuthenticateGatewayUser(ctx context.Context, username, password string) (*domain.GatewayUser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, user := range m.Users {
		if user.Username == username && user.Password == password && user.Enabled {
			u := user.GatewayUser
			return &u, nil
		}
	}
	return nil, domain.ErrInvalidCredentials
}

func (m *MemoryStore) FindGatewayUserByUsername(ctx context.Context, username string) (*domain.GatewayUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, user := range m.Users {
		if user.Username == username {
			u := user.GatewayUser
			return &u, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (m *MemoryStore) ListPublicUsers(ctx context.Context) ([]domain.GatewayUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	users := make([]domain.GatewayUser, 0, len(m.Users))
	for _, user := range m.Users {
		if user.Enabled {
			users = append(users, user.GatewayUser)
		}
	}
	return users, nil
}

func (m *MemoryStore) RecordAudit(ctx context.Context, entry domain.AuditLog) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	m.AuditLogs = append(m.AuditLogs, entry)
	return nil
}

func (m *MemoryStore) CheckPathPolicy(ctx context.Context, method, relativePath string) (pathpolicy.Decision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return pathpolicy.Decide(m.PathPolicies, method, relativePath), nil
}

// ListRouteRules returns enabled routing rules ordered by descending priority.
func (m *MemoryStore) ListRouteRules(ctx context.Context) ([]routepolicy.Rule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]routepolicy.Rule, 0, len(m.RouteRules))
	for _, rule := range m.RouteRules {
		if rule.Enabled {
			out = append(out, rule)
		}
	}
	slices.SortStableFunc(out, func(a, b routepolicy.Rule) int {
		return cmp.Compare(b.Priority, a.Priority)
	})
	return out, nil
}

func (m *MemoryStore) FindPlaybackState(ctx context.Context, gatewayUserID, itemID string) (*domain.PlaybackState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.PlaybackStates == nil {
		return nil, domain.ErrNotFound
	}
	state, ok := m.PlaybackStates[playbackStateKey(gatewayUserID, itemID)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	copyState := state.Clone()
	return &copyState, nil
}

func (m *MemoryStore) ListPlaybackStatesByItemIDs(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*domain.PlaybackState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	states := make(map[string]*domain.PlaybackState, len(itemIDs))
	for _, itemID := range itemIDs {
		if itemID == "" {
			continue
		}
		state, ok := m.PlaybackStates[playbackStateKey(gatewayUserID, itemID)]
		if !ok {
			continue
		}
		copyState := state.Clone()
		states[itemID] = &copyState
	}
	return states, nil
}

func (m *MemoryStore) UpdatePlaybackResolutions(ctx context.Context, gatewayUserID string, itemIDs []string, resolve func(*domain.PlaybackState)) error {
	if err := ctx.Err(); err != nil || len(itemIDs) == 0 {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	staged := make(map[string]*domain.PlaybackState, len(itemIDs))
	for _, id := range itemIDs {
		key := playbackStateKey(gatewayUserID, id)
		if saved := cmp.Or(staged[key], m.PlaybackStates[key]); saved != nil {
			state := saved.Clone()
			before := state
			resolve(&state)
			if state.ItemResolutionChangedFrom(before) {
				state.BoundDisplayNames(before)
				updated := saved.Clone()
				updated.ApplyResolution(state)
				staged[key] = &updated
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for key, state := range staged {
		m.PlaybackStates[key] = state
	}
	return nil
}

func (m *MemoryStore) SetEpisodesPlayed(ctx context.Context, gatewayUserID string, itemIDs []string, played bool, resolve func(*domain.PlaybackState) error) error {
	for batch := range slices.Chunk(itemIDs, 50) {
		if err := m.setEpisodesPlayedBatch(ctx, gatewayUserID, batch, played, resolve); err != nil {
			return err
		}
	}
	return nil
}

func (m *MemoryStore) setEpisodesPlayedBatch(ctx context.Context, gatewayUserID string, itemIDs []string, played bool, resolve func(*domain.PlaybackState) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.PlaybackStates == nil {
		m.PlaybackStates = map[string]*domain.PlaybackState{}
	}
	staged := make(map[string]*domain.PlaybackState, len(itemIDs))
	for _, id := range itemIDs {
		key := playbackStateKey(gatewayUserID, id)
		existing := staged[key]
		if existing == nil {
			existing = m.PlaybackStates[key]
		}
		state := domain.PlaybackState{GatewayUserID: gatewayUserID, ItemID: id}
		if existing != nil {
			state = existing.Clone()
		}
		before := state
		if err := resolve(&state); err != nil {
			return err
		}
		state.BoundDisplayNames(before)
		next := state
		if existing != nil {
			next = existing.Clone()
			next.ApplyResolution(state)
		}
		if next.ID == "" {
			next.ID = m.nextIDLocked()
			if next.UpdatedAt.IsZero() {
				next.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
			}
		}
		if next.Played != played || (!played && (next.PlaybackPositionTicks != 0 || next.PlayedPercentage != nil)) {
			at := time.Now().UTC().Truncate(time.Millisecond)
			next.UpdatedAt = at
			next.Played = played
			next.PlaybackPositionTicks = 0
			next.PlayedPercentage = nil
			if played {
				next.PlayCount++
				next.PlayedPercentage = floatPtr(100)
				next.LastPlayedDate = &at
			}
		} else if existing != nil && !state.ItemResolutionChangedFrom(before) {
			continue
		}
		cloned := next.Clone()
		staged[key] = &cloned
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for key, state := range staged {
		m.PlaybackStates[key] = state
	}
	return nil
}

func (m *MemoryStore) ListPlaybackAggregates(ctx context.Context, gatewayUserID string, seriesIDs, seasonIDs []string) (domain.PlaybackAggregates, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	aggregates := domain.PlaybackAggregates{Series: map[string]domain.PlaybackAggregate{}, Seasons: map[string]domain.PlaybackAggregate{}}
	seriesSet := playbackIDSet(seriesIDs)
	seasonSet := playbackIDSet(seasonIDs)
	if len(seriesSet) == 0 && len(seasonSet) == 0 {
		return aggregates, nil
	}
	for _, state := range m.PlaybackStates {
		if state.GatewayUserID != gatewayUserID || state.OrphanedAt != nil {
			continue
		}
		if state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode") {
			continue
		}
		if seriesSet[state.SeriesID] {
			aggregates.Series[state.SeriesID] = domain.AddPlaybackAggregate(aggregates.Series[state.SeriesID], *state)
		}
		if seasonSet[state.SeasonID] {
			aggregates.Seasons[state.SeasonID] = domain.AddPlaybackAggregate(aggregates.Seasons[state.SeasonID], *state)
		}
	}
	return aggregates, nil
}

func (m *MemoryStore) ListItemChildCounts(ctx context.Context, itemIDs []string) (map[string]domain.ItemChildCount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	counts := map[string]domain.ItemChildCount{}
	for _, itemID := range itemIDs {
		if count, ok := m.ItemChildCounts[itemChildCountKey(itemID)]; ok {
			counts[itemID] = count
		}
	}
	return counts, nil
}

func (m *MemoryStore) SaveItemChildCount(ctx context.Context, count domain.ItemChildCount) error {
	return m.SaveItemChildCounts(ctx, []domain.ItemChildCount{count})
}

func (m *MemoryStore) SaveItemChildCounts(ctx context.Context, counts []domain.ItemChildCount) error {
	deduped := make([]domain.ItemChildCount, 0, len(counts))
	indexByItemID := map[string]int{}
	for _, count := range counts {
		if count.ItemID == "" || count.ChildCount <= 0 {
			continue
		}
		if idx, ok := indexByItemID[count.ItemID]; ok {
			deduped[idx] = count
			continue
		}
		indexByItemID[count.ItemID] = len(deduped)
		deduped = append(deduped, count)
	}
	if err := ctx.Err(); err != nil || len(deduped) == 0 {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	staged := make(map[string]domain.ItemChildCount, len(deduped))
	now := time.Now().UTC().Truncate(time.Millisecond)
	var firstErr error
	for _, count := range deduped {
		if err := ctx.Err(); err != nil {
			return err
		}
		if utf8.RuneCountInString(count.ItemID) > domain.ItemChildCountItemIDMaxLength {
			if firstErr == nil {
				firstErr = errors.New("item_child_counts.item_id exceeds 80 characters")
			}
			continue
		}
		key := itemChildCountKey(count.ItemID)
		if m.ItemChildCounts[key].ChildCount == count.ChildCount {
			continue
		}
		if count.UpdatedAt.IsZero() {
			count.UpdatedAt = now
		}
		staged[key] = count
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.ItemChildCounts == nil {
		m.ItemChildCounts = map[string]domain.ItemChildCount{}
	}
	for key, count := range staged {
		m.ItemChildCounts[key] = count
	}
	return firstErr
}

func playbackIDSet(ids []string) map[string]bool {
	set := map[string]bool{}
	for _, id := range ids {
		if id != "" {
			set[id] = true
		}
	}
	return set
}

func (m *MemoryStore) SavePlaybackState(ctx context.Context, state domain.PlaybackState) error {
	_, err := m.UpdatePlaybackState(ctx, state.GatewayUserID, state.ItemID, func(current *domain.PlaybackState) {
		id := current.ID
		*current = state.Clone()
		if current.ID == "" {
			current.ID = id
		}
	})
	return err
}

func (m *MemoryStore) UpdatePlaybackState(ctx context.Context, gatewayUserID, itemID string, update func(*domain.PlaybackState)) (*domain.PlaybackState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := playbackStateKey(gatewayUserID, itemID)
	state := domain.PlaybackState{GatewayUserID: gatewayUserID, ItemID: itemID}
	if current := m.PlaybackStates[id]; current != nil {
		state = current.Clone()
	}
	before := state.Clone()
	update(&state)
	state.BoundDisplayNames(before)
	if state.ID == "" {
		state.ID = m.nextIDLocked()
	}
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	if m.PlaybackStates == nil {
		m.PlaybackStates = map[string]*domain.PlaybackState{}
	}
	stored := state.Clone()
	m.PlaybackStates[id] = &stored
	returned := state.Clone()
	return &returned, nil
}

func (m *MemoryStore) ListPlaybackStates(ctx context.Context, gatewayUserID string, filter domain.PlaybackStateFilter) ([]domain.PlaybackState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	states := make([]domain.PlaybackState, 0, len(m.PlaybackStates))
	for _, state := range m.PlaybackStates {
		if state.GatewayUserID != gatewayUserID || !filter.Matches(*state) {
			continue
		}
		states = append(states, state.Clone())
	}
	slices.SortFunc(states, domain.ComparePlaybackStatesDesc)
	return states, nil
}

func (m *MemoryStore) FindDisplayPreference(ctx context.Context, gatewayUserID, preferenceID, client string) (*domain.DisplayPreference, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	preference, ok := m.DisplayPreferences[displayPreferenceKey(gatewayUserID, preferenceID, client)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	copyPreference := *preference
	return &copyPreference, nil
}

func (m *MemoryStore) SaveDisplayPreference(ctx context.Context, preference domain.DisplayPreference) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.DisplayPreferences == nil {
		m.DisplayPreferences = map[string]*domain.DisplayPreference{}
	}
	key := displayPreferenceKey(preference.GatewayUserID, preference.PreferenceID, preference.Client)
	if existing := m.DisplayPreferences[key]; existing != nil && preference.ID == "" {
		preference.ID = existing.ID
	}
	if preference.ID == "" {
		preference.ID = m.nextIDLocked()
	}
	if preference.UpdatedAt.IsZero() {
		preference.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	copyPreference := preference
	m.DisplayPreferences[key] = &copyPreference
	return nil
}

func (m *MemoryStore) SaveSession(ctx context.Context, session *domain.Session, authFingerprint string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	user, ok := m.Users[session.GatewayUserID]
	if !ok || !user.Enabled || (user.AuthFingerprint != "" && user.AuthFingerprint != authFingerprint) {
		return domain.ErrInvalidCredentials
	}
	copySession := cloneSession(*session)
	m.Sessions[session.GatewayTokenHash] = &copySession
	return nil
}

func (m *MemoryStore) FindSessionByTokenHash(ctx context.Context, tokenHash string) (*domain.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.Sessions[tokenHash]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if user, ok := m.Users[session.GatewayUserID]; ok && !user.Enabled {
		return nil, domain.ErrNotFound
	}
	copySession := cloneSession(*session)
	return &copySession, nil
}

func (m *MemoryStore) SessionTokenExists(ctx context.Context, tokenHash string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.Sessions[tokenHash]
	return ok, nil
}

func (m *MemoryStore) RevokeSession(ctx context.Context, tokenHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if session, ok := m.Sessions[tokenHash]; ok {
		now := time.Now().UTC()
		session.RevokedAt = &now
		return nil
	}
	return domain.ErrNotFound
}

func cloneSession(session domain.Session) domain.Session {
	if session.RevokedAt != nil {
		t := *session.RevokedAt
		session.RevokedAt = &t
	}
	return session
}

func playbackStateKey(gatewayUserID, itemID string) string {
	return gatewayUserID + "\x00" + itemID
}

func itemChildCountKey(itemID string) string {
	return itemID
}

func displayPreferenceKey(gatewayUserID, preferenceID, client string) string {
	return gatewayUserID + "\x00" + preferenceID + "\x00" + client
}
