package seabird_irc

import (
	"strings"

	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-go/pb"
)

// eventFromPrivmsg converts an IRC PRIVMSG into the chat event to send to
// seabird-core. It returns nil for messages that should be ignored.
func eventFromPrivmsg(msg *irc.Message, currentNick, cmdPrefix string) *pb.ChatEvent {
	sender := msg.Prefix.Name
	user := &pb.User{Id: sender, DisplayName: sender}

	// The server's msgid is the message's ID, and a reply names the message
	// it answers by the same kind of ID. IRC doesn't say who wrote that
	// message, so the reply has no author.
	id := msg.Tags["msgid"]
	replyTo := replyRef(msg.Tags)

	body := msg.Trailing()
	isAction := false

	if ctcp, ok := parseCtcp(msg); ok {
		// Ignore everything but ACTION CTCP events
		if ctcp.Action != "ACTION" {
			return nil
		}

		body = ctcp.Text
		isAction = true
	}

	// Events carry only the block tree: core derives their text from it.
	segments := parseSegments(body)
	block := segmentsBlock(segments)

	// Commands and mentions are detected without formatting.
	text := plainText(segments)

	if msg.Params[0] == currentNick {
		if isAction {
			return &pb.ChatEvent{Inner: &pb.ChatEvent_PrivateAction{PrivateAction: &pb.PrivateActionEvent{
				Source:    user,
				RootBlock: block,
				Id:        id,
				ReplyTo:   replyTo,
			}}}
		}

		return &pb.ChatEvent{Inner: &pb.ChatEvent_PrivateMessage{PrivateMessage: &pb.PrivateMessageEvent{
			Source:    user,
			RootBlock: block,
			Id:        id,
			ReplyTo:   replyTo,
		}}}
	}

	source := &pb.ChannelSource{ChannelId: msg.Params[0], User: user}

	switch {
	case isAction:
		return &pb.ChatEvent{Inner: &pb.ChatEvent_Action{Action: &pb.ActionEvent{
			Source:    source,
			RootBlock: block,
			Id:        id,
			ReplyTo:   replyTo,
		}}}

	case strings.HasPrefix(text, cmdPrefix):
		parts := strings.SplitN(text, " ", 2)
		if len(parts) < 2 {
			parts = append(parts, "")
		}

		return &pb.ChatEvent{Inner: &pb.ChatEvent_Command{Command: &pb.CommandEvent{
			Source:  source,
			Command: strings.TrimPrefix(parts[0], cmdPrefix),
			Arg:     parts[1],
			Id:      id,
			ReplyTo: replyTo,
		}}}
	}

	if n, ok := mentionPrefixLen(text, currentNick); ok {
		rest := trimSegments(segments, n)

		return &pb.ChatEvent{Inner: &pb.ChatEvent_Mention{Mention: &pb.MentionEvent{
			Source:    source,
			RootBlock: segmentsBlock(rest),
			Id:        id,
			ReplyTo:   replyTo,
		}}}
	}

	return &pb.ChatEvent{Inner: &pb.ChatEvent_Message{Message: &pb.MessageEvent{
		Source:    source,
		RootBlock: block,
		Id:        id,
		ReplyTo:   replyTo,
	}}}
}

// replyRef returns the message a message replies to, from the client tag
// the IRCv3 spec ratified as +reply or its draft name, +draft/reply. It
// returns nil if the message isn't a reply.
func replyRef(tags irc.Tags) *pb.MessageRef {
	id := tags["+reply"]
	if id == "" {
		id = tags["+draft/reply"]
	}

	if id == "" {
		return nil
	}

	return &pb.MessageRef{Id: id}
}
