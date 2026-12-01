package ircx

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/irc.v4"
)

const pacePrefix = "ircx-pace-"

// pacer limits sending in two ways. A token bucket allows burst lines at
// once, then one per interval, which keeps us under rate-based flood
// limits like channel +f. Separately, once burst lines are waiting on the
// server, it sends a PING and waits for the reply, so a server that
// delays processing (fakelag) slows us down instead of building a backlog
// that ends in an Excess Flood.
//
// The same PINGs tell Sync callers when the server has caught up.
type pacer struct {
	interval time.Duration

	// burst is negative when sending isn't limited.
	burst int

	// tat is the theoretical arrival time: when the bucket will be full
	// again given everything sent so far.
	tat time.Time

	// sent counts lines written, and pinged is the count covered by the
	// last PING. PING tokens carry the count, so the read loop sets
	// acked to the count in each PONG. All but acked are only used from
	// the writer goroutine.
	sent   uint64
	pinged uint64
	acked  atomic.Uint64
	ack    chan struct{}

	mu      sync.Mutex
	waiters []syncWaiter
}

// syncWaiter is closed once acked reaches target.
type syncWaiter struct {
	target uint64
	done   chan struct{}
}

func newPacer(interval time.Duration, burst int) *pacer {
	return &pacer{interval: interval, burst: burst, ack: make(chan struct{}, 1)}
}

// wait blocks until another line or batch may be written, which costs one
// token. When it would leave no room for a PING among the lines waiting
// on the server, it sends one with write and waits for the reply.
func (p *pacer) wait(ctx context.Context, write func(...*irc.Message) error) error {
	if p.burst < 0 {
		return nil
	}

	unacked := p.sent - p.acked.Load()
	if unacked > 0 && unacked+1 >= uint64(p.burst) {
		if err := p.ping(write); err != nil {
			return err
		}

		for p.acked.Load() < p.pinged {
			select {
			case <-p.ack:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	delay := p.take()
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

// take spends a token, returning how long to wait until it's available.
func (p *pacer) take() time.Duration {
	now := time.Now()
	if p.tat.Before(now) {
		p.tat = now
	}

	p.tat = p.tat.Add(p.interval)

	return p.tat.Sub(now) - time.Duration(p.burst)*p.interval
}

// sync arranges for done to be closed once the server has processed
// everything sent so far.
func (p *pacer) sync(done chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.acked.Load() >= p.sent {
		close(done)
		return
	}

	p.waiters = append(p.waiters, syncWaiter{target: p.sent, done: done})
}

// flush sends a PING if a Sync is waiting on lines no PING covers yet.
func (p *pacer) flush(write func(...*irc.Message) error) error {
	p.mu.Lock()
	waiting := len(p.waiters) > 0
	p.mu.Unlock()

	if !waiting || p.pinged == p.sent {
		return nil
	}

	return p.ping(write)
}

// ping sends a PING covering everything sent so far. It counts as a line
// waiting on the server, but doesn't spend a token: tokens limit the
// message rate, and the PING is what lets the next lines go out.
func (p *pacer) ping(write func(...*irc.Message) error) error {
	p.sent++
	p.pinged = p.sent

	return write(&irc.Message{
		Command: "PING",
		Params:  []string{pacePrefix + strconv.FormatUint(p.sent, 10)},
	})
}

// handlePong records the reply to one of our PINGs, reporting whether m
// was one.
func (p *pacer) handlePong(m *irc.Message) bool {
	if m.Command != "PONG" {
		return false
	}

	token, ok := strings.CutPrefix(m.Trailing(), pacePrefix)
	if !ok {
		return false
	}

	n, err := strconv.ParseUint(token, 10, 64)
	if err != nil {
		return false
	}

	for {
		cur := p.acked.Load()
		if n <= cur || p.acked.CompareAndSwap(cur, n) {
			break
		}
	}

	select {
	case p.ack <- struct{}{}:
	default:
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	acked := p.acked.Load()
	waiters := p.waiters[:0]
	for _, w := range p.waiters {
		if w.target <= acked {
			close(w.done)
		} else {
			waiters = append(waiters, w)
		}
	}
	p.waiters = waiters

	return true
}

// paceUnits splits msgs into the units the pacer charges for: single
// lines, or a whole batch we opened. Ergo doesn't charge for lines inside
// a batch, and a server that does answers the next PING later.
func paceUnits(msgs []*irc.Message) [][]*irc.Message {
	var units [][]*irc.Message

	for i := 0; i < len(msgs); i++ {
		ref, ok := batchOpen(msgs[i])
		if !ok {
			units = append(units, msgs[i:i+1])
			continue
		}

		end := i
		for end < len(msgs)-1 && !isBatchClose(msgs[end], ref) {
			end++
		}

		units = append(units, msgs[i:end+1])
		i = end
	}

	return units
}

func batchOpen(m *irc.Message) (string, bool) {
	if m.Command != "BATCH" || len(m.Params) == 0 {
		return "", false
	}

	return strings.CutPrefix(m.Params[0], "+")
}

func isBatchClose(m *irc.Message, ref string) bool {
	return m.Command == "BATCH" && len(m.Params) > 0 && m.Params[0] == "-"+ref
}
