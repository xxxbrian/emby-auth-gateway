package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
)

// ErrPolicyConflict is returned when an optional optimistic concurrency token
// (updated timestamp) does not match the stored record.
var ErrPolicyConflict = errors.New("policy was modified; reload and retry")

// PolicyDTO is the API view of a path policy. pathpolicy stays free of JSON
// concerns; the admin API speaks snake_case like every other resource.
type PolicyDTO struct {
	ID       string    `json:"id"`
	Method   string    `json:"method"`
	Path     string    `json:"path"`
	Action   string    `json:"action"`
	Reason   string    `json:"reason"`
	Priority int       `json:"priority"`
	Enabled  bool      `json:"enabled"`
	Updated  time.Time `json:"updated,omitzero"`
}

// NewPolicyDTO converts a stored policy to its API view.
func NewPolicyDTO(p pathpolicy.Policy) PolicyDTO {
	return PolicyDTO{ID: p.ID, Method: p.Method, Path: p.Path, Action: p.Action, Reason: p.Reason, Priority: p.Priority, Enabled: p.Enabled, Updated: p.Updated}
}

// NewPolicyDTOs converts stored policies to their API view, never nil.
func NewPolicyDTOs(policies []pathpolicy.Policy) []PolicyDTO {
	out := make([]PolicyDTO, 0, len(policies))
	for _, p := range policies {
		out = append(out, NewPolicyDTO(p))
	}
	return out
}

// PolicyDecisionDTO is the API view of a path-policy preview.
type PolicyDecisionDTO struct {
	Allowed  bool   `json:"allowed"`
	Action   string `json:"action"`
	PolicyID string `json:"policy_id"`
	Reason   string `json:"reason"`
}

// NewPolicyDecisionDTO converts a decision to its API view.
func NewPolicyDecisionDTO(d pathpolicy.Decision) PolicyDecisionDTO {
	return PolicyDecisionDTO{Allowed: d.Allowed, Action: d.Action, PolicyID: d.PolicyID, Reason: d.Reason}
}

// InstallDefaultPolicies inserts missing default path policies without overwriting existing matches.
func InstallDefaultPolicies(app core.App) (created, preserved int, err error) {
	err = app.RunInTransaction(func(tx core.App) error {
		collection, err := tx.FindCollectionByNameOrId("path_policies")
		if err != nil {
			return err
		}
		records, err := tx.FindRecordsByFilter("path_policies", "", "", 0, 0)
		if err != nil {
			return err
		}
		existing := map[string]bool{}
		for _, r := range records {
			m, p := pathpolicy.NormalizedIdentity(r.GetString("method"), r.GetString("path"))
			existing[m+"\x00"+p] = true
		}
		for _, p := range pathpolicy.Defaults() {
			m, path := pathpolicy.NormalizedIdentity(p.Method, p.Path)
			key := m + "\x00" + path
			if existing[key] {
				preserved++
				continue
			}
			r := core.NewRecord(collection)
			r.Set("method", p.Method)
			r.Set("path", p.Path)
			r.Set("action", p.Action)
			r.Set("reason", p.Reason)
			r.Set("priority", p.Priority)
			r.Set("enabled", p.Enabled)
			if err := tx.Save(r); err != nil {
				return err
			}
			existing[key] = true
			created++
		}
		return nil
	})
	return
}

// ListPolicies returns all path policies.
func ListPolicies(ctx context.Context, app core.App) ([]pathpolicy.Policy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	records, err := app.FindRecordsByFilter("path_policies", "", "priority", 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]pathpolicy.Policy, 0, len(records))
	for _, r := range records {
		out = append(out, policyFromRecord(r))
	}
	return out, nil
}

// UpsertPolicy creates or updates a path policy. Action must be allow/deny; method/path are normalized.
// When p.ID is set and p.Updated is non-zero, the stored record's updated timestamp
// must match (optimistic concurrency); otherwise ErrPolicyConflict is returned.
func UpsertPolicy(ctx context.Context, app core.App, p pathpolicy.Policy) (pathpolicy.Policy, error) {
	if err := ctx.Err(); err != nil {
		return pathpolicy.Policy{}, err
	}
	action := strings.ToLower(strings.TrimSpace(p.Action))
	if action != "allow" && action != "deny" {
		return pathpolicy.Policy{}, fmt.Errorf("%w: action must be allow or deny", ErrInvalidInput)
	}
	method, path := pathpolicy.NormalizedIdentity(p.Method, p.Path)
	if method == "" {
		method = "*"
	}
	if err := pathpolicy.ValidatePattern(path); err != nil {
		return pathpolicy.Policy{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	var out pathpolicy.Policy
	err := app.RunInTransaction(func(txApp core.App) error {
		collection, err := txApp.FindCollectionByNameOrId("path_policies")
		if err != nil {
			return err
		}
		var record *core.Record
		if id := strings.TrimSpace(p.ID); id != "" {
			record, err = txApp.FindRecordById("path_policies", id)
			if err != nil {
				return err
			}
			if !p.Updated.IsZero() {
				stored := record.GetDateTime("updated").Time().UTC()
				// Millisecond precision matches PocketBase DateTime storage.
				if stored.UnixMilli() != p.Updated.UTC().UnixMilli() {
					return ErrPolicyConflict
				}
			}
		} else {
			record = core.NewRecord(collection)
		}
		record.Set("method", method)
		record.Set("path", path)
		record.Set("action", action)
		record.Set("reason", p.Reason)
		record.Set("priority", p.Priority)
		record.Set("enabled", p.Enabled)
		if err := txApp.Save(record); err != nil {
			return err
		}
		out = policyFromRecord(record)
		return nil
	})
	return out, err
}

// DeletePolicy deletes a path policy by id.
func DeletePolicy(ctx context.Context, app core.App, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: policy id is required", ErrInvalidInput)
	}
	record, err := app.FindRecordById("path_policies", id)
	if err != nil {
		return err
	}
	return app.Delete(record)
}

// PreviewPolicy evaluates method/path against stored policies.
func PreviewPolicy(ctx context.Context, app core.App, method, path string) (pathpolicy.Decision, error) {
	policies, err := ListPolicies(ctx, app)
	if err != nil {
		return pathpolicy.Decision{}, err
	}
	return pathpolicy.Decide(policies, method, path), nil
}

func policyFromRecord(r *core.Record) pathpolicy.Policy {
	p := pathpolicy.Policy{
		ID:       r.Id,
		Method:   r.GetString("method"),
		Path:     r.GetString("path"),
		Action:   r.GetString("action"),
		Reason:   r.GetString("reason"),
		Priority: r.GetInt("priority"),
		Enabled:  r.GetBool("enabled"),
	}
	if updated := r.GetDateTime("updated"); !updated.IsZero() {
		p.Updated = updated.Time().UTC()
	}
	return p
}
