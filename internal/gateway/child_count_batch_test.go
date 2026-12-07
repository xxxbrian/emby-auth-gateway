package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// countingChildCountStore records batch vs single child-count saves so tests
// can assert the personal-page path never degrades to per-item writes.
type countingChildCountStore struct {
	*MemoryStore
	mu          sync.Mutex
	batchCalls  int
	batchItems  int
	singleCalls int
}

func (c *countingChildCountStore) SaveItemChildCounts(ctx context.Context, counts []domain.ItemChildCount) error {
	c.mu.Lock()
	c.batchCalls++
	c.batchItems += len(counts)
	c.mu.Unlock()
	return c.MemoryStore.SaveItemChildCounts(ctx, counts)
}

func (c *countingChildCountStore) SaveItemChildCount(ctx context.Context, count domain.ItemChildCount) error {
	c.mu.Lock()
	c.singleCalls++
	c.mu.Unlock()
	return c.MemoryStore.SaveItemChildCount(ctx, count)
}

// bestEffortChildCountStore mirrors pbstore.SaveItemChildCounts failure policy:
// one entry failure must not prevent later valid entries from being written.
type bestEffortChildCountStore struct {
	*MemoryStore
	failIDs map[string]bool
}

func (s *bestEffortChildCountStore) SaveItemChildCounts(ctx context.Context, counts []domain.ItemChildCount) error {
	var firstErr error
	for _, count := range counts {
		if s.failIDs[count.ItemID] {
			if firstErr == nil {
				firstErr = errors.New("forced entry failure")
			}
			continue
		}
		if err := s.MemoryStore.SaveItemChildCount(ctx, count); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func TestSaveItemChildCountsBestEffortContinuesAfterEntryFailure(t *testing.T) {
	store := &bestEffortChildCountStore{
		MemoryStore: NewMemoryStore(),
		failIDs:     map[string]bool{"bad": true},
	}
	err := store.SaveItemChildCounts(context.Background(), []domain.ItemChildCount{
		{ItemID: "bad", ChildCount: 1},
		{ItemID: "good-1", ChildCount: 3},
		{ItemID: "good-2", ChildCount: 5},
	})
	if err == nil {
		t.Fatal("expected first entry failure to be returned")
	}
	counts, listErr := store.ListItemChildCounts(context.Background(), []string{"bad", "good-1", "good-2"})
	if listErr != nil {
		t.Fatalf("list: %v", listErr)
	}
	if _, ok := counts["bad"]; ok {
		t.Fatalf("failed entry should not be persisted: %#v", counts)
	}
	if counts["good-1"].ChildCount != 3 || counts["good-2"].ChildCount != 5 {
		t.Fatalf("later valid entries must still persist: %#v", counts)
	}
}
