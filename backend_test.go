package seabird_irc

import (
	"bufio"
	"context"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-go/pb"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx"
)

const testTimeout = 5 * time.Second

// testServer is a minimal IRC server for a Backend under test. It
// registers the client with the caps it offers, then answers PRIVMSGs and
// PINGs, recording the PRIVMSGs it sees.
type testServer struct {
	conn    net.Conn
	offered []string

	mu       sync.Mutex
	privmsgs []*irc.Message
}

// newTestBackend returns a backend connected to a testServer offering
// caps, once its client has finished negotiating them.
func newTestBackend(t *testing.T, caps ...string) (*Backend, *testServer) {
	t.Helper()

	cconn, sconn := net.Pipe()

	b := &Backend{
		targetNick:        "bot",
		nickCheckDuration: time.Hour,
		lastNickCheck:     time.Now(),
		logger:            zerolog.Nop(),
		outputStream:      make(chan *pb.ChatEvent, 10),
	}
	b.irc = ircx.NewClient(cconn, ircx.Config{
		Nick:      "bot",
		User:      "bot",
		Name:      "bot",
		Handler:   ircx.HandlerFunc(b.ircHandler),
		SendBurst: -1,

		ResponseTimeout: 50 * time.Millisecond,
	})

	s := &testServer{conn: sconn, offered: caps}
	go s.serve()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.irc.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = sconn.Close()
		<-done
	})

	deadline := time.Now().Add(testTimeout)
	for len(b.irc.Caps().Enabled) < len(caps) {
		if time.Now().After(deadline) {
			t.Fatalf("caps not enabled: %v", b.irc.Caps().Enabled)
		}
		time.Sleep(time.Millisecond)
	}

	return b, s
}

func (s *testServer) write(lines ...string) {
	for _, line := range lines {
		_, _ = s.conn.Write([]byte(line + "\r\n"))
	}
}

func (s *testServer) serve() {
	msgid := 0

	r := bufio.NewReader(s.conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}

		m, err := irc.ParseMessage(strings.TrimSpace(line))
		if err != nil {
			continue
		}

		switch m.Command {
		case "CAP":
			switch m.Params[0] {
			case "LS":
				s.write(":srv CAP * LS :" + strings.Join(s.offered, " "))
			case "REQ":
				s.write(":srv CAP * ACK :" + m.Params[1])
			case "END":
				s.write(":srv 001 bot :Welcome")
			}
		case "PING":
			s.write(":srv PONG srv :" + m.Params[0])
		case "PRIVMSG":
			s.mu.Lock()
			s.privmsgs = append(s.privmsgs, m)
			s.mu.Unlock()

			label := m.Tags["label"]
			if label == "" {
				continue
			}

			if m.Params[0] == "#silent" {
				continue
			}

			if m.Params[0] == "#closed" {
				s.write("@label=" + label + " :srv 404 bot #closed :Cannot send to channel")
				continue
			}

			msgid++
			s.write("@label=" + label + ";msgid=m" + strconv.Itoa(msgid) + " :bot!u@h PRIVMSG " + m.Params[0] + " :" + m.Params[1])
		}
	}
}

func (s *testServer) sent() []*irc.Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]*irc.Message(nil), s.privmsgs...)
}

func nextEvent(t *testing.T, b *Backend) *pb.ChatEvent {
	t.Helper()

	select {
	case e := <-b.outputStream:
		return e
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for event")
		return nil
	}
}

func TestWriteTextReply(t *testing.T) {
	b, s := newTestBackend(t, "batch", "echo-message", "labeled-response", "message-tags")
	ctx := context.Background()

	req := func(id string) *pb.ChatRequest {
		return &pb.ChatRequest{Id: id, Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{}}}
	}

	// A message split over two lines replies on the first, and reports
	// the IDs of both.
	err := b.writeText(ctx, b.irc.SendPrivmsg, "#chan", "one\ntwo", &pb.ReplyTarget{MessageId: "abc"}, req("r1"))
	if err != nil {
		t.Fatal(err)
	}

	got := nextEvent(t, b)
	if got.Id != "r1" || !reflect.DeepEqual(got.GetSuccess().GetMessageIds(), []string{"m1", "m2"}) {
		t.Errorf("got %v, want success for r1 with IDs m1 and m2", got)
	}

	sent := s.sent()
	if len(sent) != 2 {
		t.Fatalf("server saw %d messages, want 2", len(sent))
	}
	if sent[0].Tags["+reply"] != "abc" || sent[0].Tags["+draft/reply"] != "abc" {
		t.Errorf("first line has tags %v, want a reply to abc", sent[0].Tags)
	}
	if sent[1].Tags["+reply"] != "" || sent[1].Tags["+draft/reply"] != "" {
		t.Errorf("second line has tags %v, want no reply", sent[1].Tags)
	}

	// A target with no message ID, because the conversation has no copy of
	// it, is sent as an ordinary message.
	err = b.writeText(ctx, b.irc.SendPrivmsg, "#chan", "three", &pb.ReplyTarget{Author: &pb.User{DisplayName: "alice"}}, req("r2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := nextEvent(t, b); got.GetSuccess() == nil {
		t.Errorf("got %v, want success", got)
	}
	if last := s.sent()[2]; last.Tags["+reply"] != "" || last.Tags["+draft/reply"] != "" {
		t.Errorf("message has tags %v, want no reply", last.Tags)
	}

	// An action replies the same way.
	err = b.writeText(ctx, b.irc.SendAction, "#chan", "waves", &pb.ReplyTarget{MessageId: "def"}, req("r3"))
	if err != nil {
		t.Fatal(err)
	}
	if got := nextEvent(t, b); !reflect.DeepEqual(got.GetSuccess().GetMessageIds(), []string{"m4"}) {
		t.Errorf("got %v, want success with ID m4", got)
	}
	if last := s.sent()[3]; last.Tags["+reply"] != "def" || last.Tags["+draft/reply"] != "def" || last.Trailing() != "\x01ACTION waves\x01" {
		t.Errorf("action is %v, want a reply to def", last)
	}
}

func TestWriteTextFailure(t *testing.T) {
	b, _ := newTestBackend(t, "batch", "echo-message", "labeled-response", "message-tags")

	req := &pb.ChatRequest{Id: "r1", Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{}}}
	if err := b.writeText(context.Background(), b.irc.SendPrivmsg, "#closed", "hi", nil, req); err != nil {
		t.Fatal(err)
	}

	got := nextEvent(t, b)
	if got.Id != "r1" || !strings.Contains(got.GetFailed().GetReason(), "404") {
		t.Errorf("got %v, want failure for r1 mentioning 404", got)
	}

	// A message that can't be sent fails without ending the stream.
	if err := b.writeText(context.Background(), b.irc.SendPrivmsg, "#chan", "\n", nil, req); err != nil {
		t.Fatal(err)
	}
	if got := nextEvent(t, b); got.GetFailed().GetReason() == "" {
		t.Errorf("got %v, want a failure with a reason", got)
	}
}

func TestWriteTextWithoutTracking(t *testing.T) {
	b, s := newTestBackend(t)

	// Without message-tags, the reply is dropped.
	req := &pb.ChatRequest{Id: "r1", Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{}}}
	err := b.writeText(context.Background(), b.irc.SendPrivmsg, "#chan", "hi", &pb.ReplyTarget{MessageId: "abc"}, req)
	if err != nil {
		t.Fatal(err)
	}

	got := nextEvent(t, b)
	if got.Id != "r1" || got.GetSuccess() == nil || len(got.GetSuccess().GetMessageIds()) != 0 {
		t.Errorf("got %v, want success without IDs", got)
	}

	if sent := s.sent(); len(sent) != 1 || len(sent[0].Tags) != 0 {
		t.Errorf("server saw %v, want one message without tags", sent)
	}
}

func TestWriteTextNoResponse(t *testing.T) {
	b, _ := newTestBackend(t, "batch", "echo-message", "labeled-response", "message-tags")

	// The server never answers, so the message may well have been
	// delivered. It's reported as sent, without IDs, so it isn't retried.
	req := &pb.ChatRequest{Id: "r1", Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{}}}
	if err := b.writeText(context.Background(), b.irc.SendPrivmsg, "#silent", "hi", nil, req); err != nil {
		t.Fatal(err)
	}

	got := nextEvent(t, b)
	if got.Id != "r1" || got.GetSuccess() == nil || len(got.GetSuccess().GetMessageIds()) != 0 {
		t.Errorf("got %v, want success without IDs", got)
	}
}
