package ircx

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"gopkg.in/irc.v4"
)

const (
	messageTagsCap     = "message-tags"
	echoMessageCap     = "echo-message"
	labeledResponseCap = "labeled-response"

	labelPrefix = "ircx-"
)

// ErrNoResponse is reported by Receipt.Wait when the server doesn't answer
// a labeled send within Config.ResponseTimeout.
var ErrNoResponse = errors.New("ircx: no response from server")

// SendError is reported by Receipt.Wait when the server rejects a message.
// Code is the numeric, such as "404", or the FAIL code, and Text is the
// server's description.
type SendError struct {
	Code string
	Text string
}

func (e *SendError) Error() string {
	return fmt.Sprintf("server rejected message: %s %s", e.Code, e.Text)
}

// SendOptions change how text is sent.
type SendOptions struct {
	// Tags are client tags for the first message sent, or for the BATCH
	// line when it's sent as a multiline batch. They're dropped unless
	// message-tags is enabled.
	Tags irc.Tags
}

// Receipt is the outcome of a send, which Wait returns once the server
// has processed it.
type Receipt struct {
	client *Client
	waits  []*labelWait
}

// Wait returns the msgids the server gave the message, in send order, once
// it has answered each part. A part the server rejects makes Wait return a
// *SendError, along with the IDs of any parts that went through, and one
// it never answers gives ErrNoResponse. A rejection is reported in
// preference to a missing response.
//
// A part whose echo has no msgid adds no ID, so the IDs line up with the
// parts that have one, and the first ID is the first part's whenever that
// part has one.
//
// This needs labeled-response, echo-message, message-tags and batch to be
// enabled. Without them there are no IDs, and Wait only waits for the
// server to process everything sent so far, as Sync does.
func (r *Receipt) Wait(ctx context.Context) ([]string, error) {
	if len(r.waits) == 0 {
		return nil, r.client.Sync(ctx)
	}

	var ids []string
	var err error

	for _, w := range r.waits {
		select {
		case <-w.done:
		case <-ctx.Done():
			return ids, ctx.Err()
		}

		if w.id != "" {
			ids = append(ids, w.id)
		}
		if w.err != nil && (err == nil || (errors.Is(err, ErrNoResponse) && !errors.Is(w.err, ErrNoResponse))) {
			err = w.err
		}
	}

	return ids, err
}

// labelWait is the response to one labeled command. Its id and err are
// set before done is closed.
type labelWait struct {
	label string
	done  chan struct{}
	id    string
	err   error
	timer *time.Timer
}

// labelTracker matches labeled responses to the sends waiting on them.
type labelTracker struct {
	timeout time.Duration

	mu      sync.Mutex
	next    uint64
	pending map[string]*labelWait

	// closed is set by closeAll, after which waits are already finished
	// with closeErr.
	closed   bool
	closeErr error
}

func newLabelTracker(timeout time.Duration) labelTracker {
	return labelTracker{timeout: timeout, pending: make(map[string]*labelWait)}
}

// add registers a wait with a new label. Once the tracker is closed, the
// wait is returned already finished, since no response will come.
func (t *labelTracker) add() *labelWait {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.next++
	w := &labelWait{label: labelPrefix + strconv.FormatUint(t.next, 10), done: make(chan struct{})}

	if t.closed {
		w.err = t.closeErr
		close(w.done)
		return w
	}

	t.pending[w.label] = w

	return w
}

// forget drops waits for commands that were never queued.
func (t *labelTracker) forget(waits []*labelWait) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, w := range waits {
		delete(t.pending, w.label)
	}
}

// written starts the response timeout for each labeled command in msgs.
// Waiting from the write keeps send pacing out of the timeout.
func (t *labelTracker) written(msgs []*irc.Message) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, m := range msgs {
		w, ok := t.pending[m.Tags["label"]]
		if !ok {
			continue
		}

		w.timer = time.AfterFunc(t.timeout, func() { t.finish(w, "", ErrNoResponse) })
	}
}

// resolve finishes the wait for label with the messages the server sent
// in response. Unknown labels are ignored, since a wait may have timed out.
func (t *labelTracker) resolve(label string, msgs []*irc.Message, isEcho func(*irc.Message) bool) {
	t.mu.Lock()
	w, ok := t.pending[label]
	t.mu.Unlock()

	if !ok {
		return
	}

	id, err := responseOutcome(msgs, isEcho)
	t.finish(w, id, err)
}

func (t *labelTracker) finish(w *labelWait, id string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.pending[w.label] != w {
		return
	}
	delete(t.pending, w.label)

	if w.timer != nil {
		w.timer.Stop()
	}

	w.id, w.err = id, err
	close(w.done)
}

// closeAll finishes every wait with err, and any added later.
func (t *labelTracker) closeAll(err error) {
	t.mu.Lock()
	t.closed, t.closeErr = true, err
	waits := slices.Collect(maps.Values(t.pending))
	t.mu.Unlock()

	for _, w := range waits {
		t.finish(w, "", err)
	}
}

// responseOutcome reads the messages a server sent for one labeled command.
// Our own echo of the message has its msgid, and a FAIL or a numeric of 400
// or above is a rejection. Both can be present, such as when a later line
// of a message is refused. Anything else, such as an ACK or a notice from
// the server, proves neither, so it's neither an ID nor an error.
func responseOutcome(msgs []*irc.Message, isEcho func(*irc.Message) bool) (string, error) {
	var id string
	var err error

	for _, m := range msgs {
		switch {
		case isEcho(m):
			if id == "" {
				id = m.Tags["msgid"]
			}
		case err != nil:
		case m.Command == "FAIL":
			code := ""
			if len(m.Params) > 1 {
				code = m.Params[1]
			}

			err = &SendError{Code: code, Text: m.Trailing()}
		case isErrorNumeric(m.Command):
			err = &SendError{Code: m.Command, Text: m.Trailing()}
		}
	}

	return id, err
}

func isText(m *irc.Message) bool {
	return m.Command == "PRIVMSG" || m.Command == "NOTICE"
}

func isErrorNumeric(command string) bool {
	n, err := strconv.Atoi(command)
	return err == nil && len(command) == 3 && n >= 400 && n < 600
}

// labeledResponse handles a labeled-response batch, which wraps a command's
// responses when there's more than one. Echoes of our messages are
// consumed, and the rest delivered.
func (c *Client) labeledResponse(b *Batch) []*irc.Message {
	c.labels.resolve(b.Tags["label"], b.Messages, c.isEcho)

	var out []*irc.Message
	for _, m := range b.Messages {
		if !c.isEcho(m) && m.Command != "ACK" {
			out = append(out, m)
		}
	}

	return out
}

// isEcho reports whether m is a message from our own nick, which servers
// send back to us as the echo of what we sent.
func (c *Client) isEcho(m *irc.Message) bool {
	if !isText(m) || m.Prefix == nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	fold := foldFunc(c.isupport)

	return fold(m.Prefix.Name) == fold(c.nick)
}

// consumeEcho reports whether m shouldn't be delivered: an echo of one of
// our own messages, or a labeled acknowledgement. Any other labeled
// response, such as an error or a notice, is delivered after the send
// waiting on it is told.
func (c *Client) consumeEcho(m *irc.Message) bool {
	if label := m.Tags["label"]; label != "" {
		c.labels.resolve(label, []*irc.Message{m}, c.isEcho)

		return c.isEcho(m) || m.Command == "ACK"
	}

	return c.isEcho(m) && c.Caps().IsEnabled(echoMessageCap)
}

// tracking reports whether sends can be matched to the server's responses.
func (c *Client) tracking() bool {
	caps := c.Caps()

	return caps.IsEnabled(labeledResponseCap) && caps.IsEnabled(echoMessageCap) &&
		caps.IsEnabled(messageTagsCap) && caps.IsEnabled("batch")
}

// deliver queues msgs, which make up one message: one command per line, or
// batches of them. Tags go on the first, and with track, each command gets
// a label so the receipt can wait on its response.
func (c *Client) deliver(ctx context.Context, msgs []*irc.Message, opts SendOptions, track bool) (*Receipt, error) {
	r := &Receipt{client: c}

	if len(opts.Tags) > 0 && c.Caps().IsEnabled(messageTagsCap) {
		msgs[0].Tags = maps.Clone(opts.Tags)
	}

	if track && c.tracking() {
		for _, unit := range paceUnits(msgs) {
			w := c.labels.add()
			r.waits = append(r.waits, w)

			if unit[0].Tags == nil {
				unit[0].Tags = make(irc.Tags)
			}
			unit[0].Tags["label"] = w.label
		}
	}

	if err := c.Send(ctx, msgs...); err != nil {
		c.labels.forget(r.waits)
		return nil, err
	}

	return r, nil
}
