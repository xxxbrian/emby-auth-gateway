package gateway

import (
	"context"
	"sync"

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
