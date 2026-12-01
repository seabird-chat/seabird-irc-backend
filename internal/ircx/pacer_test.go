package ircx

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"gopkg.in/irc.v4"
)

func TestPacerAcks(t *testing.T) {
	s := newFakeServer(t, Config{
		Nick: "nick", User: "user", Name: "Real Name",
		SendBurst:    4,
		SendInterval: time.Millisecond,
	})
	s.register()

	msgs := []*irc.Message{
		{Command: "PRIVMSG", Params: []string{"#a", "1"}},
		{Command: "PRIVMSG", Params: []string{"#a", "2"}},
		{Command: "PRIVMSG", Params: []string{"#a", "3"}},
		{Command: "PRIVMSG", Params: []string{"#a", "4"}},
	}
	if err := s.client.Send(context.Background(), msgs...); err != nil {
		t.Fatal(err)
	}

	// CAP END from registration, two lines, and a PING fill the burst.
	s.expect("PRIVMSG #a 1")
	s.expect("PRIVMSG #a 2")
	s.expect("PING ircx-pace-4")

	// Nothing more is sent until the server answers.
	_ = s.conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if line, err := s.r.ReadString('\n'); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("client sent %q before the PONG", line)
	}

	s.send(":srv PONG srv ircx-pace-4")
	s.expect("PRIVMSG #a 3")
	s.expect("PRIVMSG #a 4")

	// Our PONG was handled before line 3 went out, so it'd have reached
	// the handler by now.
	for {
		select {
		case m := <-s.msgs:
			if m.Command == "PONG" {
				t.Errorf("handler received %q", m)
			}
			continue
		default:
		}
		break
	}
}

func TestPacerTake(t *testing.T) {
	p := newPacer(time.Second, 2)

	for i := range 2 {
		if d := p.take(); d > 0 {
			t.Errorf("take %d waits %v within the burst", i, d)
		}
	}

	if d := p.take(); d < 900*time.Millisecond || d > time.Second {
		t.Errorf("take after the burst waits %v, want about 1s", d)
	}
}

func TestPaceUnits(t *testing.T) {
	msgs := []*irc.Message{
		irc.MustParseMessage("PRIVMSG #a one"),
		irc.MustParseMessage("BATCH +x draft/multiline #a"),
		irc.MustParseMessage("@batch=x PRIVMSG #a two"),
		irc.MustParseMessage("@batch=x PRIVMSG #a three"),
		irc.MustParseMessage("BATCH -x"),
		irc.MustParseMessage("PRIVMSG #a four"),
	}

	var got []int
	for _, unit := range paceUnits(msgs) {
		got = append(got, len(unit))
	}

	if want := []int{1, 4, 1}; !slices.Equal(got, want) {
		t.Errorf("unit sizes %v, want %v", got, want)
	}
}
