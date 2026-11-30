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

// writeIRCMessage sends m. If msg is a request with an ID, it's followed
// by a PING carrying that ID, so the PONG tells us when m was processed.
// m may be nil to send only the PING.
func (b *Backend) writeIRCMessage(ctx context.Context, m *irc.Message, msg *pb.ChatRequest) error {
	var msgs []*irc.Message
	if m != nil {
		msgs = append(msgs, m)
	}

	if msg != nil && msg.Id != "" {
		b.requestsLock.Lock()
		b.requests[msg.Id] = msg
		b.requestsLock.Unlock()

		msgs = append(msgs, &irc.Message{
			Command: "PING",
			Params:  []string{msg.Id},
		})
	}

	return b.checkSend(b.irc.Send(ctx, msgs...), msg)
}

// writeText sends text to target with send, such as Client.Privmsg,
// followed by msg's PING as in writeIRCMessage. The client queues
// everything in order, so the PONG still comes after all of the text.
func (b *Backend) writeText(ctx context.Context, send func(context.Context, string, string) error, target, text string, msg *pb.ChatRequest) error {
	if err := send(ctx, target, text); err != nil {
		return b.checkSend(err, msg)
	}

	return b.writeIRCMessage(ctx, nil, msg)
}

// checkSend handles an error from sending for msg. A message that can't be
// sent fails its request, but shouldn't end the ingest stream.
func (b *Backend) checkSend(err error, msg *pb.ChatRequest) error {
	if errors.Is(err, ircx.ErrInvalidMessage) {
		b.logger.Warn().Err(err).Msg("dropping invalid IRC message")
		if msg != nil && msg.Id != "" {
			b.popRequest(msg.Id)
			b.writeFailure(msg.Id)
		}
		return nil
	}

	if err != nil {
		b.logger.Warn().Err(err).Msg("failed to write message to IRC")
	}

	return err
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
