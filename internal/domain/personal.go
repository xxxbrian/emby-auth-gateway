package domain

import (
	"cmp"
	"strings"
	"time"
)

const ItemChildCountItemIDMaxLength = 80

// IsPlaybackContainer reports whether itemType aggregates child episode state.
func IsPlaybackContainer(itemType string) bool {
	itemType = strings.ToLower(itemType)
	return itemType == "series" || itemType == "season"
}

type PlaybackState struct {
	ID                    string
	GatewayUserID         string
	SyntheticUserID       string
	ItemID                string
	ItemName              string
	ItemType              string
	SeriesID              string
	SeriesName            string
	SeasonID              string
	IndexNumber           int
	ParentIndexNumber     int
	RunTimeTicks          int64
	PlaybackPositionTicks int64
	Played                bool
	PlayedPercentage      *float64
	LastPlayedDate        *time.Time
	PlayCount             int
	IsFavorite            bool
	Likes                 *bool
	HideFromResume        bool
	Fingerprint           string
	OrphanedAt            *time.Time
	LastSeenAt            *time.Time
	UpdatedAt             time.Time
}

type PlaybackStateFilter struct {
	Played          *bool
	Favorite        *bool
	Resumable       *bool
	SeriesID        string
	SeasonID        string
	IncludeOrphaned bool

	IncludeUnscoped            bool
	IncludeContainerCandidates bool
	IncludeNextUpCandidates    bool
}

func (s PlaybackState) IsResumable() bool {
	return s.PlaybackPositionTicks > 0 && !s.HideFromResume && !(s.Played && IsPlaybackContainer(s.ItemType))
}

// Matches reports whether state satisfies filter, sharing PocketBase candidate predicate semantics.
func (f PlaybackStateFilter) Matches(state PlaybackState) bool {
	if !f.IncludeOrphaned && state.OrphanedAt != nil {
		return false
	}
	if f.Played != nil && state.Played != *f.Played &&
		!(f.IncludeContainerCandidates && (state.ItemType == "" || IsPlaybackContainer(state.ItemType))) {
		return false
	}
	if f.Favorite != nil && state.IsFavorite != *f.Favorite {
		return false
	}
	if f.Resumable != nil && state.IsResumable() != *f.Resumable {
		// Episode history and hidden containers can affect the next episode
		// even when there is no saved position. Older rows can lack a type.
		kind := strings.TrimSpace(state.ItemType)
		candidate := kind == "" || strings.EqualFold(kind, "Episode") || (state.HideFromResume && IsPlaybackContainer(kind))
		if !f.IncludeNextUpCandidates || !*f.Resumable || !candidate {
			return false
		}
	}
	if f.SeriesID != "" && state.SeriesID != f.SeriesID && !(f.IncludeUnscoped && state.SeriesID == "") {
		return false
	}
	if f.SeasonID != "" && state.SeasonID != f.SeasonID && !(f.IncludeUnscoped && state.SeasonID == "") {
		return false
	}
	return true
}

// ComparePlaybackStatesDesc orders rows newest-updated first with deterministic ID tie-breakers.
func ComparePlaybackStatesDesc(a, b PlaybackState) int {
	if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
		return order
	}
	return cmp.Or(cmp.Compare(b.ID, a.ID), cmp.Compare(b.ItemID, a.ItemID))
}

func (after PlaybackState) ItemResolutionChangedFrom(before PlaybackState) bool {
	if before.OrphanedAt != after.OrphanedAt || before.SyntheticUserID != after.SyntheticUserID {
		return true
	}
	after.BoundDisplayNames(before)
	return before.ItemName != after.ItemName ||
		before.ItemType != after.ItemType ||
		before.SeriesID != after.SeriesID ||
		before.SeriesName != after.SeriesName ||
		before.SeasonID != after.SeasonID ||
		before.IndexNumber != after.IndexNumber ||
		before.ParentIndexNumber != after.ParentIndexNumber ||
		before.RunTimeTicks != after.RunTimeTicks ||
		before.Fingerprint != after.Fingerprint
}

// BoundDisplayNames limits changed names to the stored display length without rewriting existing values.
func (state *PlaybackState) BoundDisplayNames(before PlaybackState) {
	bound := func(name, previous string) string {
		if len(name) > 255 && name != previous {
			runes := []rune(name)
			return string(runes[:min(255, len(runes))])
		}
		return name
	}
	state.ItemName = bound(state.ItemName, before.ItemName)
	state.SeriesName = bound(state.SeriesName, before.SeriesName)
}

// ApplyResolution copies only resolution-owned identity metadata onto state.
func (state *PlaybackState) ApplyResolution(src PlaybackState) {
	state.SyntheticUserID, state.ItemName, state.ItemType = src.SyntheticUserID, src.ItemName, src.ItemType
	state.SeriesID, state.SeriesName, state.SeasonID = src.SeriesID, src.SeriesName, src.SeasonID
	state.IndexNumber, state.ParentIndexNumber, state.RunTimeTicks = src.IndexNumber, src.ParentIndexNumber, src.RunTimeTicks
	state.Fingerprint = src.Fingerprint
	state.OrphanedAt, state.LastSeenAt = cloneTimePtr(src.OrphanedAt), cloneTimePtr(src.LastSeenAt)
}

// Clone returns a deep copy of state with detached pointer fields.
func (s PlaybackState) Clone() PlaybackState {
	if s.PlayedPercentage != nil {
		v := *s.PlayedPercentage
		s.PlayedPercentage = &v
	}
	if s.Likes != nil {
		v := *s.Likes
		s.Likes = &v
	}
	s.LastPlayedDate = cloneTimePtr(s.LastPlayedDate)
	s.OrphanedAt = cloneTimePtr(s.OrphanedAt)
	s.LastSeenAt = cloneTimePtr(s.LastSeenAt)
	return s
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

type PlaybackAggregate struct {
	PlayedCount      int
	KnownItemCount   int
	TotalItemCount   int
	LastPlayedDate   *time.Time
	LastActivityDate *time.Time
}

// AddPlaybackAggregate folds one playback state into a series or season
// aggregate. Stores share it so aggregate arithmetic is defined once.
func AddPlaybackAggregate(aggregate PlaybackAggregate, state PlaybackState) PlaybackAggregate {
	if state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode") {
		return aggregate
	}
	aggregate.KnownItemCount++
	if state.Played {
		aggregate.PlayedCount++
	}
	if state.LastPlayedDate != nil && (aggregate.LastPlayedDate == nil || state.LastPlayedDate.After(*aggregate.LastPlayedDate)) {
		t := *state.LastPlayedDate
		aggregate.LastPlayedDate = &t
	}
	activity := state.UpdatedAt
	if state.LastPlayedDate != nil && state.LastPlayedDate.After(activity) {
		activity = *state.LastPlayedDate
	}
	if !activity.IsZero() && (aggregate.LastActivityDate == nil || activity.After(*aggregate.LastActivityDate)) {
		t := activity
		aggregate.LastActivityDate = &t
	}
	return aggregate
}

type PlaybackAggregates struct {
	Series  map[string]PlaybackAggregate
	Seasons map[string]PlaybackAggregate
}

type ItemChildCount struct {
	ItemID     string
	ChildCount int
	UpdatedAt  time.Time
}

type DisplayPreference struct {
	ID              string
	GatewayUserID   string
	SyntheticUserID string
	PreferenceID    string
	Client          string
	PayloadJSON     string
	UpdatedAt       time.Time
}
