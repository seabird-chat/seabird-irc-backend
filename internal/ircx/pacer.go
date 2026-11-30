package ircx

import (
	"context"
	"time"
)

// pacer is a token bucket allowing burst messages at once, then one
// message per interval. It's only used from the writer goroutine.
type pacer struct {
	interval time.Duration
	burst    int

	// tat is the theoretical arrival time: when the bucket will be full
	// again given everything sent so far.
	tat time.Time
}

// wait blocks until n messages may be sent, or ctx is done. A group larger
// than the burst waits until the bucket would have drained enough to
// cover it.
func (p *pacer) wait(ctx context.Context, n int) error {
	now := time.Now()
	if p.tat.Before(now) {
		p.tat = now
	}

	p.tat = p.tat.Add(time.Duration(n) * p.interval)

	delay := p.tat.Sub(now) - time.Duration(p.burst)*p.interval
	if delay <= 0 {
		return nil
	}

	t := time.NewTimer(delay)
	defer t.Stop()

	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
