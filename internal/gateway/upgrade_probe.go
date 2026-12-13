package gateway

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// The singleton upstream shares credentials across routed WebSocket endpoints.
// Only a successful check on its default endpoint can skip another preflight.
const upgradeProbeTTL = 30 * time.Second

type upgradeProbeCache struct {
	mu      sync.Mutex
	current *upgradeProbe
}

type upgradeProbeKey struct {
	sourceID     string
	generationID string
	serverID     string
	userID       string
	tokenHash    string
}

func probeKey(up upstreamRequestSnapshot) upgradeProbeKey {
	return upgradeProbeKey{
		sourceID: up.sourceID, generationID: up.generationID,
		serverID: up.serverID, userID: up.userID, tokenHash: HashToken(up.token),
	}
}

type upgradeProbe struct {
	key        upgradeProbeKey
	defaultURL string
	done       chan struct{}

	// Readers wait for done before inspecting the result.
	status    int
	err       error
	abandoned bool
	expires   time.Time
}

// Detach pending checks too, so a late success cannot repopulate the cache
// after a rejected handshake or an upstream 401.
func (c *upgradeProbeCache) invalidate(up upstreamRequestSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil && c.current.key == probeKey(up) {
		c.current = nil
	}
}

func (c *upgradeProbeCache) acquire(defaultURL string, key upgradeProbeKey) (*upgradeProbe, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.current; p != nil && p.defaultURL == defaultURL && p.key == key {
		select {
		case <-p.done:
			if time.Now().Before(p.expires) {
				return p, false
			}
		default:
			return p, false
		}
	}
	c.current = &upgradeProbe{key: key, defaultURL: defaultURL, done: make(chan struct{})}
	return c.current, true
}

func (c *upgradeProbeCache) probe(ctx context.Context, defaultURL string, up upstreamRequestSnapshot,
	fetch func(context.Context, string, upstreamRequestSnapshot) (int, error),
) (int, error) {
	key := probeKey(up)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		p, owner := c.acquire(defaultURL, key)
		if owner {
			defer close(p.done)
			p.status, p.err = fetch(ctx, defaultURL, up)
			p.abandoned = p.err != nil && ctx.Err() != nil
			if p.err == nil && p.status >= http.StatusOK && p.status < http.StatusMultipleChoices {
				p.expires = time.Now().Add(upgradeProbeTTL)
			} else {
				// Share failures only with existing waiters. A newer probe may
				// already be running if this one was invalidated mid-flight.
				c.mu.Lock()
				if c.current == p {
					c.current = nil
				}
				c.mu.Unlock()
			}
			return p.status, p.err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-p.done:
			// Retry only when the probing client left, not on upstream timeouts.
			if !p.abandoned {
				return p.status, p.err
			}
		}
	}
}
