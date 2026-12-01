package ircx

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/irc.v4"
)

func TestRegister(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	if got := s.client.CurrentNick(); got != "nick" {
		t.Errorf("CurrentNick() = %q, want %q", got, "nick")
	}
}

func TestRegisterPass(t *testing.T) {
	s := newFakeServer(t, Config{Nick: "nick", User: "user", Name: "Real Name", Pass: "secret"})

	s.expect("CAP LS 302")
	s.expect("PASS secret")
	s.expect("NICK nick")
	s.expect("USER user 0 * :Real Name")
}

func TestNickInUse(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.expectRegistration()

	s.send(":srv 433 * nick :Nickname is already in use")
	s.expect("NICK nick_")

	s.send(":srv CAP * LS :")
	s.expect("CAP END")
	s.send(":srv 001 nick_ :Welcome")
	s.nextMsg("001")

	if got := s.client.CurrentNick(); got != "nick_" {
		t.Errorf("CurrentNick() = %q, want %q", got, "nick_")
	}

	s.send(":nick_!user@host NICK :other")
	s.nextMsg("NICK")

	if got := s.client.CurrentNick(); got != "other" {
		t.Errorf("CurrentNick() = %q, want %q", got, "other")
	}
}

func TestCapNegotiation(t *testing.T) {
	s := newFakeServer(t, Config{}, func(c *Client) {
		c.RequestCap("a")
		c.RequestCap("b")
		c.RequestCap("missing")
		c.RequireCap("r")
	})
	s.expectRegistration()

	s.send(":srv CAP * LS * :a r=val")
	s.send(":srv CAP * LS :b c")

	// Required caps go on their own line, ahead of optional ones.
	s.expect("CAP REQ r")
	s.expect("CAP REQ :a b")

	s.send(":srv CAP * ACK r")

	// A NAK of a multi-cap line retries each cap on its own.
	s.send(":srv CAP * NAK :a b")
	s.expect("CAP REQ a")
	s.expect("CAP REQ b")

	s.send(":srv CAP * ACK a")
	s.send(":srv CAP * NAK b")
	s.expect("CAP END")

	s.send(":srv 001 nick :Welcome")
	s.nextMsg("001")

	caps := s.client.Caps()
	wantAvailable := map[string]string{"a": "", "b": "", "c": "", "r": "val"}
	if !reflect.DeepEqual(caps.Available, wantAvailable) {
		t.Errorf("Available = %v, want %v", caps.Available, wantAvailable)
	}

	wantEnabled := map[string]struct{}{"a": {}, "r": {}}
	if !reflect.DeepEqual(caps.Enabled, wantEnabled) {
		t.Errorf("Enabled = %v, want %v", caps.Enabled, wantEnabled)
	}
}

func TestCapNotify(t *testing.T) {
	s := newFakeServer(t, Config{}, func(c *Client) {
		c.RequestCap("a")
	})
	s.register()

	s.send(":srv CAP nick NEW :a z")
	s.expect("CAP REQ a")

	s.send(":srv CAP nick ACK a")
	s.nextCap("ACK")
	if !s.client.Caps().IsEnabled("a") {
		t.Fatal("a not enabled after ACK")
	}

	s.send(":srv CAP nick DEL a")
	s.nextCap("DEL")
	caps := s.client.Caps()
	if caps.IsEnabled("a") || caps.IsAvailable("a") {
		t.Errorf("a still present after DEL: %+v", caps)
	}
}

func TestRequiredCapErrors(t *testing.T) {
	tests := []struct {
		name   string
		script func(s *fakeServer)
		want   CapError
	}{
		{
			name: "not offered",
			script: func(s *fakeServer) {
				s.send(":srv CAP * LS :other")
			},
			want: CapError{Name: "r", Reason: "not offered"},
		},
		{
			name: "rejected",
			script: func(s *fakeServer) {
				s.send(":srv CAP * LS :r")
				s.expect("CAP REQ r")
				s.send(":srv CAP * NAK r")
			},
			want: CapError{Name: "r", Reason: "rejected"},
		},
		{
			name: "no cap support",
			script: func(s *fakeServer) {
				s.send(":srv 001 nick :Welcome")
			},
			want: CapError{Name: "r", Reason: "not offered"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeServer(t, Config{}, func(c *Client) {
				c.RequireCap("r")
			})
			s.expectRegistration()
			tt.script(s)

			s.expect("QUIT :" + tt.want.Error())

			var capErr *CapError
			if err := s.wait(); !errors.As(err, &capErr) || *capErr != tt.want {
				t.Errorf("Run() = %v, want %v", err, &tt.want)
			}
		})
	}
}

func TestRequestCapAfterRun(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	defer func() {
		if recover() == nil {
			t.Error("RequestCap after Run didn't panic")
		}
	}()

	s.client.RequestCap("late")
}

func TestISupport(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	s.send(`:srv 005 nick CASEMAPPING=rfc1459 PREFIX=(ov)@+ NETWORK=Foo\x20Net EXCEPTS :are supported`)
	s.nextMsg("005")
	s.send(":srv 005 nick -EXCEPTS :are supported")
	s.nextMsg("005")

	want := ISupport{"CASEMAPPING": "rfc1459", "PREFIX": "(ov)@+", "NETWORK": "Foo Net"}
	if got := s.client.ISupport(); !reflect.DeepEqual(got, want) {
		t.Errorf("ISupport() = %v, want %v", got, want)
	}
}

func TestPingPong(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	s.send("PING :token here")
	s.expect("PONG :token here")
}

func TestKeepalive(t *testing.T) {
	s := newFakeServer(t, Config{
		Nick: "nick", User: "user", Name: "Real Name",
		PingFrequency: 20 * time.Millisecond,
		PingTimeout:   20 * time.Millisecond,
	})
	s.register()

	// Answer one ping, then go quiet.
	line := s.readLine()
	token, ok := strings.CutPrefix(line, "PING ")
	if !ok {
		t.Fatalf("client sent %q, want a PING", line)
	}
	s.send("PONG srv " + token)

	if line := s.readLine(); !strings.HasPrefix(line, "PING ") {
		t.Fatalf("client sent %q, want a PING", line)
	}

	if err := s.wait(); !errors.Is(err, ErrPingTimeout) {
		t.Errorf("Run() = %v, want %v", err, ErrPingTimeout)
	}
}

func TestParseErrorIsRecoverable(t *testing.T) {
	var mu sync.Mutex
	var traced []error

	s := newFakeServer(t, Config{
		Nick: "nick", User: "user", Name: "Real Name",
		TraceRead: func(_ *irc.Message, err error) {
			if err != nil {
				mu.Lock()
				traced = append(traced, err)
				mu.Unlock()
			}
		},
	})
	s.register()

	s.send("@only-tags")
	s.send(":a!b@c PRIVMSG #chan :still here")
	if got := s.nextMsg("PRIVMSG").Trailing(); got != "still here" {
		t.Errorf("Trailing() = %q, want %q", got, "still here")
	}

	mu.Lock()
	defer mu.Unlock()

	var pe *ParseError
	if len(traced) != 1 || !errors.As(traced[0], &pe) || pe.Line != "@only-tags" {
		t.Errorf("traced errors = %v, want one ParseError for @only-tags", traced)
	}
}

func TestSendAndShutdown(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	ctx := context.Background()
	err := s.client.Send(ctx,
		&irc.Message{Command: "PRIVMSG", Params: []string{"#chan", "one"}},
		&irc.Message{Command: "PRIVMSG", Params: []string{"#chan", "two words"}},
	)
	if err != nil {
		t.Fatalf("Send() = %v", err)
	}

	shutdown := make(chan error, 1)
	go func() { shutdown <- s.client.Shutdown(ctx) }()

	s.expect("PRIVMSG #chan one")
	s.expect("PRIVMSG #chan :two words")

	if _, err := s.r.ReadString('\n'); !errors.Is(err, io.EOF) {
		t.Errorf("read after shutdown = %v, want EOF", err)
	}

	if err := <-shutdown; err != nil {
		t.Errorf("Shutdown() = %v", err)
	}

	if err := s.wait(); err != nil {
		t.Errorf("Run() = %v, want nil", err)
	}

	if err := s.client.Send(ctx, &irc.Message{Command: "PING"}); !errors.Is(err, ErrClosed) {
		t.Errorf("Send() after close = %v, want %v", err, ErrClosed)
	}
}

func TestSendInvalid(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	err := s.client.Send(context.Background(), &irc.Message{
		Command: "PRIVMSG",
		Params:  []string{"#chan", "one\r\nQUIT"},
	})
	if !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("Send() = %v, want %v", err, ErrInvalidMessage)
	}
}

func TestRunContextCancel(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	s.cancel()
	if err := s.wait(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run() = %v, want %v", err, context.Canceled)
	}
}

func TestRunTwice(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	if err := s.client.Run(context.Background()); err == nil {
		t.Error("second Run() = nil, want error")
	}
}

func TestSync(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	errc := make(chan error, 1)
	go func() { errc <- s.client.Sync(context.Background()) }()

	// The client counts CAP END as line 1, so the PING is line 2.
	s.expect("PING ircx-pace-2")

	select {
	case err := <-errc:
		t.Fatalf("Sync returned %v before the PONG", err)
	case <-time.After(20 * time.Millisecond):
	}

	s.send(":srv PONG srv ircx-pace-2", ":srv PING after")
	s.expect("PONG after")

	if err := <-errc; err != nil {
		t.Errorf("Sync() = %v", err)
	}

	// The PONG went to Sync, so the handler's next message is the PING.
	select {
	case m := <-s.msgs:
		if m.Command != "PING" {
			t.Errorf("handler received %q", m)
		}
	case <-time.After(testTimeout):
		t.Fatal("handler received nothing")
	}

	// With nothing sent since, there's nothing to wait for.
	if err := s.client.Sync(context.Background()); err != nil {
		t.Errorf("Sync() = %v", err)
	}

	if err := s.client.Privmsg(context.Background(), "#a", "hi"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { errc <- s.client.Sync(ctx) }()
	s.expect("PRIVMSG #a hi")
	s.expect("PING ircx-pace-4")
	cancel()

	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("Sync() = %v, want %v", err, context.Canceled)
	}
}
