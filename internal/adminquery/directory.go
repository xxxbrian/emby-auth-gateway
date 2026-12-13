package adminquery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

// MaxSearchLength bounds the directory search text.
const MaxSearchLength = 255

// Matches sessionFromRecord, including the strict expiry boundary.
const sessionActiveWhere = "revoked_at = '' AND expires_at > {:now}"

// UserListRow is a user directory row with its number of active sessions.
type UserListRow struct {
	UserDTO
	ActiveSessions int `json:"active_sessions"`
}

// UserPage is one page of the user directory. Total counts every user the
// search matches, UserCount every user and ActiveCount every active session;
// none of them depend on the cursor.
type UserPage struct {
	Items       []UserListRow `json:"items"`
	HasMore     bool          `json:"has_more"`
	NextCursor  string        `json:"next_cursor"`
	Total       int           `json:"total"`
	ActiveCount int           `json:"active_count"`
	UserCount   int           `json:"user_count"`
}

// UserListFilter selects one page of the user directory. Query is a literal,
// case-insensitive substring of the username or synthetic_user_id.
type UserListFilter struct {
	Limit  int
	Cursor string
	Query  string
}

// SessionPage is one page of gateway sessions, newest first. ActiveCount
// counts every active session in the user scope, whatever Active says.
type SessionPage struct {
	Items       []SessionDTO `json:"items"`
	HasMore     bool         `json:"has_more"`
	NextCursor  string       `json:"next_cursor"`
	Total       int          `json:"total"`
	ActiveCount int          `json:"active_count"`
}

// SessionListFilter selects one page of gateway sessions. A nil Active keeps
// all sessions, true only active ones and false only inactive ones.
type SessionListFilter struct {
	UserID string
	Active *bool
	Limit  int
	Cursor string
}

// ListUsersPage returns one page of users in username order, each with its
// active session count.
func (q *Querier) ListUsersPage(ctx context.Context, f UserListFilter) (UserPage, error) {
	page := UserPage{Items: []UserListRow{}}
	ctx, cancel := context.WithTimeout(ctx, AuditQueryTimeout)
	defer cancel()

	term := strings.TrimSpace(f.Query)
	if strings.ContainsRune(term, 0) || !utf8.ValidString(term) {
		return page, invalidQuery("invalid search query")
	}
	if utf8.RuneCountInString(term) > MaxSearchLength {
		return page, invalidQuery("search query is too long")
	}
	limit := directoryLimit(f.Limit)
	if err := q.acquire(ctx); err != nil {
		return page, err
	}
	defer q.release()
	now := q.now()
	var match dbx.Expression
	if term != "" {
		match = dbx.NewExp("(username GLOB {:pattern} OR synthetic_user_id GLOB {:pattern})",
			dbx.Params{"pattern": userSearchPattern(term)})
	}
	scope := "users:" + term
	query := q.app.RecordQuery("users").WithContext(ctx).Where(match)
	if raw := strings.TrimSpace(f.Cursor); raw != "" {
		c, err := decodeUserCursor(raw, scope)
		if err != nil {
			return page, err
		}
		query.AndWhere(dbx.NewExp("(username, id) > ({:name}, {:id})", dbx.Params{"name": c.Name, "id": c.ID}))
	}
	var records []*core.Record
	if err := query.OrderBy("username", "id").Limit(int64(limit + 1)).All(&records); err != nil {
		return page, err
	}
	page.HasMore = len(records) > limit
	if page.HasMore {
		records = records[:limit]
	}
	userIDs := make([]any, 0, len(records))
	for _, r := range records {
		userIDs = append(userIDs, r.Id)
	}
	active, err := q.activeSessionCounts(ctx, userIDs, now)
	if err != nil {
		return page, err
	}
	for _, r := range records {
		page.Items = append(page.Items, UserListRow{UserDTO: userFromRecord(r), ActiveSessions: active[r.Id]})
	}
	if page.HasMore {
		page.NextCursor = encodeUserCursor(scope, records[len(records)-1])
	}
	if err := q.app.RecordQuery("users").Select("count(*)").WithContext(ctx).Row(&page.UserCount); err != nil {
		return page, err
	}
	page.Total = page.UserCount
	if match != nil {
		if err := q.app.RecordQuery("users").Select("count(*)").Where(match).WithContext(ctx).Row(&page.Total); err != nil {
			return page, err
		}
	}
	activeCount := q.app.RecordQuery("gateway_sessions").Select("count(*)").
		Where(dbx.NewExp(sessionActiveWhere, dbx.Params{"now": dateString(now)})).WithContext(ctx)
	if err := activeCount.Row(&page.ActiveCount); err != nil {
		return page, err
	}
	return page, nil
}

// ListSessionsPage returns one page of gateway sessions, newest first.
func (q *Querier) ListSessionsPage(ctx context.Context, f SessionListFilter) (SessionPage, error) {
	page := SessionPage{Items: []SessionDTO{}}
	ctx, cancel := context.WithTimeout(ctx, AuditQueryTimeout)
	defer cancel()

	userID := strings.TrimSpace(f.UserID)
	if len(userID) > 80 {
		return page, invalidQuery("invalid user id")
	}
	limit := directoryLimit(f.Limit)
	if err := q.acquire(ctx); err != nil {
		return page, err
	}
	defer q.release()
	now := q.now()
	var scopeFilter dbx.Expression
	if userID != "" {
		scopeFilter = dbx.HashExp{"gateway_user": userID}
	}
	scope := "sessions:" + userID + ":all"
	query := q.app.RecordQuery("gateway_sessions").WithContext(ctx).Where(scopeFilter)
	params := dbx.Params{"now": dateString(now)}
	if f.Active != nil {
		scope = "sessions:" + userID + ":" + strconv.FormatBool(*f.Active)
		condition := sessionActiveWhere
		if !*f.Active {
			condition = "NOT (" + condition + ")"
		}
		query.AndWhere(dbx.NewExp(condition, params))
	}
	if raw := strings.TrimSpace(f.Cursor); raw != "" {
		c, err := decodeRecordCursor(raw, scope)
		if err != nil {
			return page, err
		}
		query.AndWhere(dbx.NewExp("(created, id) < ({:created}, {:id})", dbx.Params{"created": c.Time, "id": c.ID}))
	}
	var records []*core.Record
	if err := query.OrderBy("created DESC", "id DESC").Limit(int64(limit + 1)).All(&records); err != nil {
		return page, err
	}
	page.HasMore = len(records) > limit
	if page.HasMore {
		records = records[:limit]
	}
	for _, r := range records {
		page.Items = append(page.Items, sessionFromRecord(r, now))
	}
	if page.HasMore {
		page.NextCursor = encodeRecordCursor(scope, records[len(records)-1], "created")
	}
	summary := q.app.RecordQuery("gateway_sessions").
		Select("count(*)", "count(*) FILTER (WHERE "+sessionActiveWhere+")").
		Where(scopeFilter).Bind(params).WithContext(ctx)
	if err := summary.Row(&page.Total, &page.ActiveCount); err != nil {
		return page, err
	}
	if f.Active != nil {
		if *f.Active {
			page.Total = page.ActiveCount
		} else {
			page.Total -= page.ActiveCount
		}
	}
	return page, nil
}

// directoryLimit defaults to and caps at MaxListLimit.
func directoryLimit(limit int) int {
	if limit <= 0 || limit > MaxListLimit {
		return MaxListLimit
	}
	return limit
}

func dateString(t time.Time) string { return t.UTC().Format(types.DefaultDateLayout) }

// SQLite LIKE folds only ASCII. Build a bound GLOB pattern with explicit
// Unicode case variants, quoting the three characters that open glob syntax.
func userSearchPattern(term string) string {
	var out strings.Builder
	out.WriteByte('*')
	for _, r := range term {
		switch {
		case r == '[' || r == '*' || r == '?':
			out.WriteByte('[')
			out.WriteRune(r)
			out.WriteByte(']')
		case unicode.SimpleFold(r) != r:
			out.WriteByte('[')
			out.WriteRune(r)
			for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
				out.WriteRune(next)
			}
			out.WriteByte(']')
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('*')
	return out.String()
}

// userCursor is the (username, id) keyset position of the user directory.
type userCursor struct {
	Scope string `json:"scope"`
	Name  string `json:"name"`
	ID    string `json:"id"`
}

func encodeUserCursor(scope string, record *core.Record) string {
	b, _ := json.Marshal(userCursor{Scope: scope, Name: record.GetString("username"), ID: record.Id})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeUserCursor(raw, scope string) (userCursor, error) {
	if len(raw) > 8192 {
		return userCursor{}, invalidQuery("invalid cursor")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	var c userCursor
	if err != nil || json.Unmarshal(b, &c) != nil || c.Scope != scope || c.Name == "" || len(c.Name) > 2048 || c.ID == "" || len(c.ID) > 80 {
		return userCursor{}, invalidQuery("invalid cursor")
	}
	return c, nil
}

// sessionCount is one grouped active-session count.
type sessionCount struct {
	GatewayUser string `db:"gateway_user"`
	Total       int    `db:"total"`
}

// activeSessionCounts counts active sessions per user for one page of users
// in a single grouped query, so listing never becomes N+1.
func (q *Querier) activeSessionCounts(ctx context.Context, userIDs []any, now time.Time) (map[string]int, error) {
	counts := make(map[string]int, len(userIDs))
	if len(userIDs) == 0 {
		return counts, nil
	}
	var rows []sessionCount
	query := q.app.RecordQuery("gateway_sessions").Select("gateway_user", "count(*) AS total").
		Where(dbx.In("gateway_user", userIDs...)).
		AndWhere(dbx.NewExp(sessionActiveWhere, dbx.Params{"now": dateString(now)})).
		GroupBy("gateway_user").WithContext(ctx)
	if err := query.All(&rows); err != nil {
		return nil, err
	}
	for _, row := range rows {
		counts[row.GatewayUser] = row.Total
	}
	return counts, nil
}
