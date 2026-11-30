package ircx

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"gopkg.in/irc.v4"
)

const sendQueueLen = 64

var (
	// ErrClosed is returned when sending on a client that has stopped.
	ErrClosed = errors.New("ircx: client closed")

	// ErrPingTimeout is returned by Run when the server stops responding.
	ErrPingTimeout = errors.New("ircx: ping timeout")
)

// Handler is called for each message read from the server, after the
// client has done its own processing of it.
type Handler interface {
	Handle(ctx context.Context, c *Client, m *irc.Message)
}

type HandlerFunc func(ctx context.Context, c *Client, m *irc.Message)

func (f HandlerFunc) Handle(ctx context.Context, c *Client, m *irc.Message) {
	f(ctx, c, m)
}

type Config struct {
	Nick string
	User string
	Name string
	Pass string

	Handler Handler

	// PingFrequency is how often to ping the server once registered, and
	// PingTimeout is how long to wait for any reply after each ping.
	// Defaults are 60s and 10s.
	PingFrequency time.Duration
	PingTimeout   time.Duration

	// SendBurst messages may be sent at once, after which sends are
	// paced to one per SendInterval. Defaults are 10 and 1s.
	SendInterval time.Duration
	SendBurst    int

	// TraceRead, if set, is called for each message read from the
	// connection. On a read or parse error, m is nil and err is set.
	TraceRead func(m *irc.Message, err error)

	// TraceWrite, if set, is called for each message after it's written
	// to the connection, with the write error, if any.
	TraceWrite func(m *irc.Message, err error)
}

// Client is a single IRC connection. It handles registration, CAP
// negotiation, ISUPPORT, batches, multiline messages, channel tracking,
// keepalive, and send pacing.
type Client struct {
	conn  *Conn
	cfg   Config
	pacer pacer

	// queue carries message groups to the writer. A nil group asks the
	// writer to close the connection once everything ahead of it is sent.
	queue chan []*irc.Message
	done  chan struct{}

	started   atomic.Bool
	shutdown  atomic.Bool
	lastRead  atomic.Int64
	batchRefs atomic.Uint64

	// batches is only used from the read loop.
	batches batcher

	mu         sync.Mutex
	nick       string
	registered bool
	isupport   ISupport
	caps       capState
	tracker    tracker
}

func NewClient(nc net.Conn, cfg Config) *Client {
	if cfg.PingFrequency == 0 {
		cfg.PingFrequency = 60 * time.Second
	}
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = 10 * time.Second
	}
	if cfg.SendInterval == 0 {
		cfg.SendInterval = time.Second
	}
	if cfg.SendBurst == 0 {
		cfg.SendBurst = 10
	}

	c := &Client{
		conn:     NewConn(nc),
		cfg:      cfg,
		pacer:    pacer{interval: cfg.SendInterval, burst: cfg.SendBurst},
		queue:    make(chan []*irc.Message, sendQueueLen),
		done:     make(chan struct{}),
		nick:     cfg.Nick,
		isupport: make(ISupport),
		caps:     newCapState(),
		tracker:  newTracker(),
		batches:  newBatcher(),
	}

	// Without multi-prefix, NAMES only shows each member's highest prefix.
	c.caps.want("multi-prefix", false)

	c.caps.want("batch", false)
	c.caps.want(multilineCap, false)
	c.batches.handlers[multilineCap] = joinMultiline

	return c
}

// RequestCap asks for name during negotiation, continuing without it if
// the server doesn't offer it or refuses it. It must be called before Run.
func (c *Client) RequestCap(name string) {
	c.wantCap(name, false)
}

// RequireCap asks for name during negotiation. If the server doesn't
// offer it or refuses it, Run quits and returns a *CapError. It must be
// called before Run.
func (c *Client) RequireCap(name string) {
	c.wantCap(name, true)
}

func (c *Client) wantCap(name string, required bool) {
	if c.started.Load() {
		panic("ircx: caps must be requested before Run")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.caps.want(name, required)
}

// Caps returns a snapshot of the current capability state.
func (c *Client) Caps() Caps {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.caps.snapshot()
}

// ISupport returns a snapshot of the tokens the server advertised.
func (c *Client) ISupport() ISupport {
	c.mu.Lock()
	defer c.mu.Unlock()

	return maps.Clone(c.isupport)
}

// Channel returns a snapshot of the joined channel name, if any.
func (c *Client) Channel(name string) (Channel, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.tracker.channel(foldFunc(c.isupport), name)
}

// Channels returns snapshots of all joined channels, sorted by casefolded
// name.
func (c *Client) Channels() []Channel {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.tracker.snapshot()
}

// Fold casefolds s using the server's CASEMAPPING.
func (c *Client) Fold(s string) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return foldFunc(c.isupport)(s)
}

func (c *Client) CurrentNick() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.nick
}

// Send queues msgs to be written in order, without other queued messages
// in between. It returns once they're queued; write errors end the
// connection and are returned from Run.
func (c *Client) Send(ctx context.Context, msgs ...*irc.Message) error {
	for _, m := range msgs {
		if _, err := encode(m); err != nil {
			return err
		}
	}

	if len(msgs) == 0 {
		return nil
	}

	// Check first: once closed, the queue may still have room.
	select {
	case <-c.done:
		return ErrClosed
	default:
	}

	select {
	case c.queue <- slices.Clone(msgs):
		return nil
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown writes everything already queued, then closes the connection.
// If ctx is done first, the connection is closed immediately. Run returns
// nil after a shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	c.shutdown.Store(true)

	select {
	case c.queue <- nil:
	case <-c.done:
		return nil
	case <-ctx.Done():
		_ = c.conn.Close()
		return ctx.Err()
	}

	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		_ = c.conn.Close()
		return ctx.Err()
	}
}

// Run registers with the server and processes messages until the
// connection ends, ctx is done, or Shutdown is called. It may only be
// called once.
func (c *Client) Run(ctx context.Context) error {
	if c.started.Swap(true) {
		return errors.New("ircx: Run called more than once")
	}
	defer close(c.done)
	defer c.conn.Close()

	g, gctx := errgroup.WithContext(ctx)
	stop := context.AfterFunc(gctx, func() { _ = c.conn.Close() })
	defer stop()

	if err := c.register(gctx); err != nil {
		return err
	}

	g.Go(func() error { return c.writeLoop(gctx) })
	g.Go(func() error { return c.keepalive(gctx) })
	g.Go(func() error { return c.readLoop(gctx) })

	err := g.Wait()

	switch {
	case c.shutdown.Load():
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return err
	}
}

func (c *Client) register(ctx context.Context) error {
	msgs := []*irc.Message{{Command: "CAP", Params: []string{"LS", "302"}}}
	if c.cfg.Pass != "" {
		msgs = append(msgs, &irc.Message{Command: "PASS", Params: []string{c.cfg.Pass}})
	}
	msgs = append(msgs,
		&irc.Message{Command: "NICK", Params: []string{c.cfg.Nick}},
		&irc.Message{Command: "USER", Params: []string{c.cfg.User, "0", "*", c.cfg.Name}},
	)

	if err := c.pacer.wait(ctx, len(msgs)); err != nil {
		return err
	}

	return c.write(msgs...)
}

func (c *Client) write(msgs ...*irc.Message) error {
	err := c.conn.Write(msgs...)
	if c.cfg.TraceWrite != nil {
		for _, m := range msgs {
			c.cfg.TraceWrite(m, err)
		}
	}

	if err != nil {
		return fmt.Errorf("write: %w", err)
	}

	return nil
}

func (c *Client) traceRead(m *irc.Message, err error) {
	if c.cfg.TraceRead != nil {
		c.cfg.TraceRead(m, err)
	}
}

func (c *Client) writeLoop(ctx context.Context) error {
	for {
		var msgs []*irc.Message
		select {
		case <-ctx.Done():
			return nil
		case msgs = <-c.queue:
		}

		if msgs == nil {
			return c.conn.Close()
		}

		// Lines are paced one at a time. The group still goes out
		// contiguously, since this is the only goroutine draining the
		// queue.
		for _, m := range msgs {
			if err := c.pacer.wait(ctx, 1); err != nil {
				return nil
			}

			if err := c.write(m); err != nil {
				return err
			}
		}
	}
}

// keepalive pings the server once registered and fails if nothing at all
// is read within PingTimeout of a ping. Pings skip the send queue so a
// backlog of paced messages can't cause a false timeout.
func (c *Client) keepalive(ctx context.Context) error {
	t := time.NewTicker(c.cfg.PingFrequency)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}

		c.mu.Lock()
		registered := c.registered
		c.mu.Unlock()

		if !registered {
			continue
		}

		sent := time.Now()
		err := c.write(&irc.Message{
			Command: "PING",
			Params:  []string{strconv.FormatInt(sent.UnixNano(), 10)},
		})
		if err != nil {
			return err
		}

		wait := time.NewTimer(c.cfg.PingTimeout)
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil
		case <-wait.C:
		}

		if c.lastRead.Load() < sent.UnixNano() {
			return ErrPingTimeout
		}
	}
}

func (c *Client) readLoop(ctx context.Context) error {
	for {
		m, err := c.conn.ReadMessage()
		if err != nil {
			var pe *ParseError
			if errors.As(err, &pe) {
				c.traceRead(nil, err)
				continue
			}

			if ctx.Err() == nil && !c.shutdown.Load() {
				c.traceRead(nil, err)
			}

			return fmt.Errorf("read: %w", err)
		}

		c.lastRead.Store(time.Now().UnixNano())
		c.traceRead(m, nil)

		for _, m := range c.batches.handle(m) {
			if err := c.handle(ctx, m); err != nil {
				return err
			}

			if c.cfg.Handler != nil {
				c.cfg.Handler.Handle(ctx, c, m)
			}
		}
	}
}

func (c *Client) handle(ctx context.Context, m *irc.Message) error {
	// The tracker needs our nick from before this message changes it.
	c.mu.Lock()
	c.tracker.handle(m, c.nick, c.isupport)
	c.mu.Unlock()

	switch m.Command {
	case "PING":
		// Reply directly so a send backlog can't delay it past the
		// server's ping timeout.
		return c.write(&irc.Message{Command: "PONG", Params: m.Params})

	case "CAP":
		c.mu.Lock()
		out, err := c.caps.handle(m)
		c.mu.Unlock()

		if err != nil {
			return c.abort(err)
		}

		return c.Send(ctx, out...)

	case irc.RPL_WELCOME:
		c.mu.Lock()
		if len(m.Params) > 0 {
			c.nick = m.Params[0]
		}
		c.registered = true
		err := c.caps.welcome()
		c.mu.Unlock()

		if err != nil {
			return c.abort(err)
		}

	case irc.RPL_ISUPPORT:
		c.mu.Lock()
		c.isupport.update(m)
		c.mu.Unlock()

	case "NICK":
		c.mu.Lock()
		if m.Prefix != nil && len(m.Params) > 0 && strings.EqualFold(m.Prefix.Name, c.nick) {
			c.nick = m.Params[0]
		}
		c.mu.Unlock()

	case irc.ERR_NICKNAMEINUSE, irc.ERR_ERRONEUSNICKNAME, irc.ERR_NICKCOLLISION, irc.ERR_UNAVAILRESOURCE:
		c.mu.Lock()
		registered := c.registered
		if !registered {
			c.nick += "_"
		}
		nick := c.nick
		c.mu.Unlock()

		// Once registered, the server keeps our old nick, so there's
		// nothing to recover.
		if !registered {
			return c.Send(ctx, &irc.Message{Command: "NICK", Params: []string{nick}})
		}
	}

	return nil
}

// abort quits instead of finishing registration, then returns err.
func (c *Client) abort(err error) error {
	_ = c.write(&irc.Message{Command: "QUIT", Params: []string{err.Error()}})
	return err
}
