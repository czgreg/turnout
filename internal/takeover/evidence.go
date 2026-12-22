package takeover

import (
	"context"
	"time"
)

type proof struct {
	generation string
	at         time.Time
}

// The probe selector is owned by the topology writer. DoH and the watchdog
// have separate listeners and can run throughout a long comparison.
func (c *Controller) probe(ctx context.Context, via, target string, size int) sample {
	s := c.engine.probe(ctx, via, target, size, false)
	if s.Reachable && !c.publishing.Load() && c.state.Plan != nil && ctx.Err() == nil {
		c.recordProof(c.state.Generation)
	}
	return s
}

func (c *Controller) recordProof(gen string) {
	c.positive.Store(&proof{gen, c.now()})
}
