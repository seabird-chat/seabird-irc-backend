package ircx

import (
	"errors"
	"net"
	"strings"
	"testing"

	"gopkg.in/irc.v4"
)

func TestConnReadMessage(t *testing.T) {
	cconn, sconn := net.Pipe()
	t.Cleanup(func() { cconn.Close(); sconn.Close() })

	go func() {
		_, _ = sconn.Write([]byte("\r\n" +
			"PRIVMSG #a :" + strings.Repeat("x", maxServerTagsLen+maxLineLen) + "\r\n" +
			"PRIVMSG #a :after\r\n"))
	}()

	c := NewConn(cconn)

	// The empty line is skipped, and the long line is reported without
	// losing sync with the stream.
	_, err := c.ReadMessage()
	var pe *ParseError
	if !errors.As(err, &pe) || !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("ReadMessage() = %v, want ParseError wrapping ErrLineTooLong", err)
	}

	m, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage() = %v", err)
	}
	if got := m.Trailing(); got != "after" {
		t.Errorf("Trailing() = %q, want %q", got, "after")
	}
}

func TestEncode(t *testing.T) {
	tests := []struct {
		name    string
		msg     *irc.Message
		want    string
		invalid bool
	}{
		{
			name: "trailing with space",
			msg:  &irc.Message{Command: "PRIVMSG", Params: []string{"#a", "hi there"}},
			want: "PRIVMSG #a :hi there",
		},
		{
			name: "tags",
			msg:  &irc.Message{Tags: irc.Tags{"label": "a b"}, Command: "PING", Params: []string{"x"}},
			want: `@label=a\sb PING x`,
		},
		{
			name:    "empty command",
			msg:     &irc.Message{},
			invalid: true,
		},
		{
			name:    "newline",
			msg:     &irc.Message{Command: "PRIVMSG", Params: []string{"#a", "x\nQUIT"}},
			invalid: true,
		},
		{
			name:    "nul",
			msg:     &irc.Message{Command: "PRIVMSG", Params: []string{"#a", "x\x00"}},
			invalid: true,
		},
		{
			name:    "space in middle param",
			msg:     &irc.Message{Command: "PRIVMSG", Params: []string{"#a #b", "x"}},
			invalid: true,
		},
		{
			name:    "empty middle param",
			msg:     &irc.Message{Command: "PRIVMSG", Params: []string{"", "x"}},
			invalid: true,
		},
		{
			name:    "too long",
			msg:     &irc.Message{Command: "PRIVMSG", Params: []string{"#a", strings.Repeat("x", maxLineLen)}},
			invalid: true,
		},
		{
			name: "long tags don't count against line",
			msg: &irc.Message{
				Tags:    irc.Tags{"t": strings.Repeat("x", 1000)},
				Command: "PRIVMSG",
				Params:  []string{"#a", strings.Repeat("x", 400)},
			},
			want: "@t=" + strings.Repeat("x", 1000) + " PRIVMSG #a " + strings.Repeat("x", 400),
		},
		{
			name: "too many tags",
			msg: &irc.Message{
				Tags:    irc.Tags{"t": strings.Repeat("x", maxClientTagsLen)},
				Command: "PING",
			},
			invalid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := encode(tt.msg)
			if tt.invalid {
				if !errors.Is(err, ErrInvalidMessage) {
					t.Errorf("encode() = %q, %v, want ErrInvalidMessage", got, err)
				}
				return
			}

			if err != nil || got != tt.want {
				t.Errorf("encode() = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}
