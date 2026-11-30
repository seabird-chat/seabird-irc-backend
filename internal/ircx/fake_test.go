package ircx

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"gopkg.in/irc.v4"
)

const testTimeout = 2 * time.Second

// fakeServer is the server end of a client under test. Tests script the
// exchange line by line with expect and send.
type fakeServer struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader

	client *Client
	cancel context.CancelFunc
	msgs   chan *irc.Message
	done   chan struct{}
	err    error
}

// newFakeServer starts a client on one end of a pipe and returns the
// other end. Messages passed to the client's handler are available from
// msgs.
func newFakeServer(t *testing.T, cfg Config, setup ...func(*Client)) *fakeServer {
	t.Helper()

	cconn, sconn := net.Pipe()

	if cfg.Nick == "" {
		cfg = Config{Nick: "nick", User: "user", Name: "Real Name"}
	}
	if cfg.SendInterval == 0 {
		cfg.SendInterval = time.Millisecond
	}

	s := &fakeServer{
		t:    t,
		conn: sconn,
		r:    bufio.NewReader(sconn),
		msgs: make(chan *irc.Message, 100),
		done: make(chan struct{}),
	}

	cfg.Handler = HandlerFunc(func(_ context.Context, _ *Client, m *irc.Message) {
		s.msgs <- m
	})

	s.client = NewClient(cconn, cfg)
	for _, fn := range setup {
		fn(s.client)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		defer close(s.done)
		s.err = s.client.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		_ = sconn.Close()
		<-s.done
	})

	return s
}

// expect reads the next line from the client and fails unless it's want.
func (s *fakeServer) expect(want string) {
	s.t.Helper()

	if got := s.readLine(); got != want {
		s.t.Fatalf("client sent %q, want %q", got, want)
	}
}

func (s *fakeServer) readLine() string {
	s.t.Helper()

	_ = s.conn.SetReadDeadline(time.Now().Add(testTimeout))
	line, err := s.r.ReadString('\n')
	if err != nil {
		s.t.Fatalf("reading from client: %v", err)
	}

	return strings.TrimSuffix(line, "\r\n")
}

func (s *fakeServer) send(lines ...string) {
	s.t.Helper()

	_ = s.conn.SetWriteDeadline(time.Now().Add(testTimeout))
	for _, line := range lines {
		if _, err := s.conn.Write([]byte(line + "\r\n")); err != nil {
			s.t.Fatalf("writing to client: %v", err)
		}
	}
}

// register runs through registration with no caps offered.
func (s *fakeServer) register() {
	s.t.Helper()

	s.expectRegistration()
	s.send(":srv CAP * LS :")
	s.expect("CAP END")
	s.send(":srv 001 nick :Welcome")
	s.nextMsg("001")
}

func (s *fakeServer) expectRegistration() {
	s.t.Helper()

	s.expect("CAP LS 302")
	s.expect("NICK nick")
	s.expect("USER user 0 * :Real Name")
}

// nextCap waits for the handler to receive a CAP message with the given
// subcommand.
func (s *fakeServer) nextCap(sub string) {
	s.t.Helper()

	for {
		if m := s.nextMsg("CAP"); len(m.Params) > 1 && m.Params[1] == sub {
			return
		}
	}
}

// nextMsg waits for the handler to receive a message, skipping any with
// other commands.
func (s *fakeServer) nextMsg(command string) *irc.Message {
	s.t.Helper()

	timeout := time.After(testTimeout)
	for {
		select {
		case m := <-s.msgs:
			if m.Command == command {
				return m
			}
		case <-timeout:
			s.t.Fatalf("timed out waiting for %s", command)
		}
	}
}

// wait returns Run's result once it exits.
func (s *fakeServer) wait() error {
	s.t.Helper()

	select {
	case <-s.done:
		return s.err
	case <-time.After(testTimeout):
		s.t.Fatal("timed out waiting for Run to return")
		return nil
	}
}
