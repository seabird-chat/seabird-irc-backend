package seabird_irc

import (
	"context"
	"errors"
	"strings"

	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-go/pb"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx"
)

type CTCPMessage struct {
	Action string
	Text   string
}

func parseCtcp(msg *irc.Message) (*CTCPMessage, bool) {
	lastArg := msg.Trailing()

	if !(strings.HasPrefix(lastArg, "\x01") && strings.HasSuffix(lastArg, "\x01")) {
		return nil, false
	}

	split := strings.SplitN(strings.TrimPrefix(strings.TrimSuffix(lastArg, "\x01"), "\x01"), " ", 2)
	ret := &CTCPMessage{
		Action: split[0],
	}

	if len(split) == 2 {
		ret.Text = split[1]
	}

	return ret, true
}

// writeIRCMessage sends m, then reports the result of msg, if it's a
// request with an ID, as in finish.
func (b *Backend) writeIRCMessage(ctx context.Context, m *irc.Message, msg *pb.ChatRequest) error {
	return b.finish(ctx, b.irc.Send(ctx, m), nil, msg)
}

// writeText sends text to target with send, such as Client.SendPrivmsg, as
// a reply to replyTo if it names a message. It then reports the result of
// msg as in finish.
func (b *Backend) writeText(ctx context.Context, send func(context.Context, string, string, ircx.SendOptions) (*ircx.Receipt, error), target, text string, replyTo *pb.ReplyTarget, msg *pb.ChatRequest) error {
	receipt, err := send(ctx, target, text, ircx.SendOptions{Tags: replyTags(replyTo)})
	return b.finish(ctx, err, receipt, msg)
}

// replyTags returns the client tags that make a message a reply to the
// message replyTo names, or nil if it doesn't name one. Servers drop client
// tags they don't know, and some only know the draft name, so both are sent.
func replyTags(replyTo *pb.ReplyTarget) irc.Tags {
	id := replyTo.GetMessageId()
	if id == "" {
		return nil
	}

	return irc.Tags{"+draft/reply": id, "+reply": id}
}

// finish handles err from sending for msg. A message that can't be sent
// fails its request, but shouldn't end the ingest stream. Otherwise the
// result is reported once the server has processed what was sent, using
// receipt if it's a message.
func (b *Backend) finish(ctx context.Context, err error, receipt *ircx.Receipt, msg *pb.ChatRequest) error {
	hasID := msg != nil && msg.Id != ""

	if errors.Is(err, ircx.ErrInvalidMessage) {
		b.logger.Warn().Err(err).Msg("dropping invalid IRC message")
		if hasID {
			b.writeFailure(msg.Id, err.Error())
		}
		return nil
	}

	if err != nil {
		return err
	}

	if hasID {
		go b.confirm(ctx, msg, receipt)
	}

	return nil
}

// renderText returns the text to send for a message. With multiline, the
// client splits long lines so they arrive intact, so they aren't wrapped
// here.
func (b *Backend) renderText(text string, root *pb.Block) string {
	if b.irc.MultilineEnabled() {
		return strings.Join(renderUnwrapped(text, root), "\n")
	}

	return strings.Join(renderLines(text, root), "\n")
}
