package ircx

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/irc.v4"
)

const (
	multilineCap    = "draft/multiline"
	multilineConcat = "draft/multiline-concat"

	// Defaults for the prefix the server adds when relaying our messages,
	// used when ISUPPORT doesn't give USERLEN or HOSTLEN.
	defaultUserLen = 10
	defaultHostLen = 63
)

var errNoText = fmt.Errorf("%w: no text to send", ErrInvalidMessage)

// joinMultiline turns a draft/multiline batch into a single message, with
// lines joined by "\n" except where the concat tag says to join them
// directly. The result can't be sent back as-is: it's for handlers only.
func joinMultiline(b *Batch) []*irc.Message {
	if len(b.Messages) == 0 {
		return nil
	}

	first := b.Messages[0]

	var text strings.Builder
	for i, m := range b.Messages {
		if _, concat := m.Tags[multilineConcat]; i > 0 && !concat {
			text.WriteByte('\n')
		}
		text.WriteString(m.Trailing())
	}

	prefix := b.Prefix
	if prefix == nil || prefix.Name == "" {
		prefix = first.Prefix
	}

	target := ""
	if len(b.Params) > 0 {
		target = b.Params[0]
	}

	return []*irc.Message{{
		Tags:    maps.Clone(b.Tags),
		Prefix:  prefix,
		Command: first.Command,
		Params:  []string{target, text.String()},
	}}
}

// multilineLimits are the draft/multiline cap's values. lines is 0 when
// the server sets no line limit.
type multilineLimits struct {
	bytes int
	lines int
}

func parseMultilineLimits(value string) (multilineLimits, bool) {
	var lim multilineLimits

	for kv := range strings.SplitSeq(value, ",") {
		k, v, _ := strings.Cut(kv, "=")
		n, err := strconv.Atoi(v)
		if err != nil {
			continue
		}

		switch k {
		case "max-bytes":
			lim.bytes = n
		case "max-lines":
			lim.lines = n
		}
	}

	return lim, lim.bytes > 0
}

// Privmsg sends text to target. Text containing newlines, or too long for
// one line, is sent as a draft/multiline batch when the server supports
// it, and as separate lines otherwise.
func (c *Client) Privmsg(ctx context.Context, target, text string) error {
	_, err := c.sendText(ctx, "PRIVMSG", target, text, SendOptions{}, false)
	return err
}

// SendPrivmsg is Privmsg with options. The receipt reports the msgids the
// server gave the message.
func (c *Client) SendPrivmsg(ctx context.Context, target, text string, opts SendOptions) (*Receipt, error) {
	return c.sendText(ctx, "PRIVMSG", target, text, opts, true)
}

// Notice is Privmsg for NOTICE.
func (c *Client) Notice(ctx context.Context, target, text string) error {
	_, err := c.sendText(ctx, "NOTICE", target, text, SendOptions{}, false)
	return err
}

// Action sends text to target as CTCP ACTIONs. CTCP can't span a
// multiline batch, so each line is sent as its own ACTION.
func (c *Client) Action(ctx context.Context, target, text string) error {
	_, err := c.sendAction(ctx, target, text, SendOptions{}, false)
	return err
}

// SendAction is Action with options. The receipt reports the msgids the
// server gave the message.
func (c *Client) SendAction(ctx context.Context, target, text string, opts SendOptions) (*Receipt, error) {
	return c.sendAction(ctx, target, text, opts, true)
}

func (c *Client) sendAction(ctx context.Context, target, text string, opts SendOptions, track bool) (*Receipt, error) {
	// The CTCP framing takes up part of each line.
	max := c.maxText("PRIVMSG", target) - len("\x01ACTION \x01")

	var msgs []*irc.Message
	for _, line := range splitLines(text) {
		for _, chunk := range wrap(line, max) {
			msgs = append(msgs, &irc.Message{
				Command: "PRIVMSG",
				Params:  []string{target, "\x01ACTION " + chunk + "\x01"},
			})
		}
	}

	if len(msgs) == 0 {
		return nil, errNoText
	}

	return c.deliver(ctx, msgs, opts, track)
}

// MultilineEnabled reports whether Privmsg and Notice send multiline
// batches: draft/multiline and batch are both enabled.
func (c *Client) MultilineEnabled() bool {
	_, ok := c.multilineLimits()
	return ok
}

func (c *Client) multilineLimits() (multilineLimits, bool) {
	caps := c.Caps()
	if !caps.IsEnabled(multilineCap) || !caps.IsEnabled("batch") {
		return multilineLimits{}, false
	}

	return parseMultilineLimits(caps.Available[multilineCap])
}

func (c *Client) sendText(ctx context.Context, command, target, text string, opts SendOptions, track bool) (*Receipt, error) {
	max := c.maxText(command, target)
	if max <= 0 {
		return nil, fmt.Errorf("%w: target %q leaves no room for text", ErrInvalidMessage, target)
	}

	lines := splitLines(text)

	if lim, ok := c.multilineLimits(); ok && (len(lines) > 1 || len(lines[0]) > max) {
		return c.deliver(ctx, c.multilineBatches(command, target, lines, max, lim), opts, track)
	}

	var msgs []*irc.Message
	for _, line := range lines {
		// Servers reject empty messages, so blank lines are dropped.
		for _, chunk := range wrap(line, max) {
			msgs = append(msgs, &irc.Message{Command: command, Params: []string{target, chunk}})
		}
	}

	if len(msgs) == 0 {
		return nil, errNoText
	}

	return c.deliver(ctx, msgs, opts, track)
}

// multilineBatches sends lines as one or more batches within the
// server's limits. Lines too long for the wire are split at any rune
// boundary and marked to be concatenated, so they arrive intact.
func (c *Client) multilineBatches(command, target string, lines []string, max int, lim multilineLimits) []*irc.Message {
	var out, cur []*irc.Message
	size := 0
	ref := ""

	flush := func() {
		if len(cur) == 0 {
			return
		}

		out = append(out, &irc.Message{Command: "BATCH", Params: []string{"+" + ref, multilineCap, target}})
		out = append(out, cur...)
		out = append(out, &irc.Message{Command: "BATCH", Params: []string{"-" + ref}})
		cur, size = nil, 0
	}

	for _, line := range lines {
		for i, chunk := range splitBytes(line, max) {
			// Counting a newline for every line keeps us under the limit
			// whichever way the server counts them.
			n := len(chunk) + 1
			if len(cur) > 0 && (size+n > lim.bytes || (lim.lines > 0 && len(cur) >= lim.lines)) {
				flush()
			}

			if len(cur) == 0 {
				ref = c.nextBatchRef()
			}

			tags := irc.Tags{"batch": ref}

			// A batch can't start with a concat line, so a line split
			// across batches arrives as two messages.
			if i > 0 && len(cur) > 0 {
				tags[multilineConcat] = ""
			}

			cur = append(cur, &irc.Message{Tags: tags, Command: command, Params: []string{target, chunk}})
			size += n
		}
	}
	flush()

	return out
}

func (c *Client) nextBatchRef() string {
	return "ircx" + strconv.FormatUint(c.batchRefs.Add(1), 10)
}

// maxText returns how many bytes of text fit in one command to target,
// leaving room for the prefix the server adds when relaying it.
func (c *Client) maxText(command, target string) int {
	c.mu.Lock()
	nick := c.nick
	userLen := atoiDefault(c.isupport["USERLEN"], defaultUserLen)
	hostLen := atoiDefault(c.isupport["HOSTLEN"], defaultHostLen)
	c.mu.Unlock()

	// ":nick!~user@host " plus "COMMAND target :" plus CRLF.
	prefix := 1 + len(nick) + 1 + 1 + userLen + 1 + hostLen + 1
	return maxLineLen - 2 - prefix - len(command) - 1 - len(target) - 2
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}

	return n
}

// splitLines splits text into lines, accepting CRLF as well as LF.
func splitLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

// wrap splits line into chunks of at most max bytes, breaking at the last
// space where there is one. It returns nothing for an empty line.
func wrap(line string, max int) []string {
	var out []string

	for len(line) > max {
		cut := runeBoundary(line, max)
		if i := strings.LastIndexByte(line[:cut], ' '); i > 0 {
			cut = i
		}

		out = append(out, line[:cut])
		line = strings.TrimLeft(line[cut:], " ")
	}

	if line != "" {
		out = append(out, line)
	}

	return out
}

// splitBytes splits line into chunks of at most max bytes at rune
// boundaries, keeping every byte. An empty line is one empty chunk.
func splitBytes(line string, max int) []string {
	out := []string{}

	for len(line) > max {
		cut := runeBoundary(line, max)
		out = append(out, line[:cut])
		line = line[cut:]
	}

	return append(out, line)
}

// runeBoundary returns the largest index no greater than n that doesn't
// split a rune. It's at least 1, so splitting always makes progress.
func runeBoundary(s string, n int) int {
	for i := n; i > 0; i-- {
		if utf8.RuneStart(s[i]) {
			return i
		}
	}

	return n
}
