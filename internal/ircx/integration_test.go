package ircx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/irc.v4"
)

// The tests in this file run against a real Ergo server. The binary comes
// from ERGO_BIN, or ergo on PATH, as in the devShell; the tests are
// skipped when neither is available.

const ergoConfig = `
network:
    name: ircxtest
server:
    name: ircx.test
    listeners:
        "%s": {}
    casemapping: ascii
    enforce-utf8: true
    max-sendq: 96k
datastore:
    path: ircd.db
limits:
    nicklen: 32
    identlen: 20
    channellen: 64
    awaylen: 390
    kicklen: 390
    topiclen: 390
    multiline:
        max-bytes: 4096
        max-lines: 100
history:
    enabled: false
`

func ergoBinary(t *testing.T) string {
	t.Helper()

	if bin := os.Getenv("ERGO_BIN"); bin != "" {
		return bin
	}

	bin, err := exec.LookPath("ergo")
	if err != nil {
		t.Skip("ergo not found; set ERGO_BIN or run in the devShell")
	}

	return bin
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startErgo runs an Ergo server in a temporary directory until the test
// ends, and returns its address.
func startErgo(t *testing.T) string {
	t.Helper()

	bin := ergoBinary(t)
	dir := t.TempDir()

	// Listening on port 0 picks a free port, which Ergo is started on.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close()

	conf := filepath.Join(dir, "ircd.yaml")
	if err := os.WriteFile(conf, fmt.Appendf(nil, ergoConfig, addr), 0o644); err != nil {
		t.Fatal(err)
	}

	logs := &lockedBuffer{}
	cmd := exec.Command(bin, "run", "--conf", conf)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("ergo output:\n%s", logs.String())
		}
	})

	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
			return addr
		}

		if time.Now().After(deadline) {
			t.Fatalf("ergo didn't start listening on %s: %v\n%s", addr, err, logs.String())
		}

		time.Sleep(50 * time.Millisecond)
	}
}

type liveClient struct {
	*Client
	msgs chan *irc.Message
	done chan struct{}
	err  error
}

// connect starts a client against addr and waits for it to register.
func connect(t *testing.T, addr, nick string, setup ...func(*Client)) *liveClient {
	t.Helper()

	lc := startClient(t, addr, nick, setup...)
	lc.waitFor(t, func(m *irc.Message) bool { return m.Command == irc.RPL_WELCOME })

	return lc
}

func startClient(t *testing.T, addr, nick string, setup ...func(*Client)) *liveClient {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	nc, err := Dial(ctx, "irc://"+addr)
	if err != nil {
		t.Fatal(err)
	}

	lc := &liveClient{
		msgs: make(chan *irc.Message, 1000),
		done: make(chan struct{}),
	}

	lc.Client = NewClient(nc, Config{
		Nick: nick,
		User: nick,
		Name: "ircx test",

		// A short interval keeps tests fast, while the ping-based limit
		// still runs against a real server.
		SendInterval: time.Millisecond,

		Handler: HandlerFunc(func(_ context.Context, _ *Client, m *irc.Message) {
			lc.msgs <- m
		}),

		// Logged lines are only shown when the test fails.
		TraceRead: func(m *irc.Message, err error) {
			if err == nil {
				t.Logf("%s <-- %s", nick, m)
			}
		},
		TraceWrite: func(m *irc.Message, err error) {
			t.Logf("%s --> %s", nick, m)
		},
	})
	for _, fn := range setup {
		fn(lc.Client)
	}

	go func() {
		defer close(lc.done)
		lc.err = lc.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-lc.done
	})

	return lc
}

// waitFor waits for the handler to receive a message matching fn.
func (lc *liveClient) waitFor(t *testing.T, fn func(*irc.Message) bool) *irc.Message {
	t.Helper()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-lc.msgs:
			if fn(m) {
				return m
			}
		case <-lc.done:
			t.Fatalf("client stopped: %v", lc.err)
		case <-timeout:
			t.Fatal("timed out waiting for message")
		}
	}
}

func (lc *liveClient) send(t *testing.T, command string, params ...string) {
	t.Helper()

	if err := lc.Send(context.Background(), &irc.Message{Command: command, Params: params}); err != nil {
		t.Fatalf("Send(%s) = %v", command, err)
	}
}

func isCommand(command string, params ...string) func(*irc.Message) bool {
	return func(m *irc.Message) bool {
		if m.Command != command || len(m.Params) < len(params) {
			return false
		}

		for i, p := range params {
			if m.Params[i] != p {
				return false
			}
		}

		return true
	}
}

func TestErgoRegister(t *testing.T) {
	addr := startErgo(t)
	c := connect(t, addr, "alice")

	if got := c.CurrentNick(); got != "alice" {
		t.Errorf("CurrentNick() = %q, want alice", got)
	}

	caps := c.Caps()
	if !caps.IsEnabled("multi-prefix") {
		t.Errorf("multi-prefix not enabled: %v", caps.Enabled)
	}
	if v := caps.Available["draft/multiline"]; v == "" {
		t.Errorf("draft/multiline value missing from %v", caps.Available)
	}

	// The last 005 line can arrive after 001, so wait for the token we
	// check rather than racing it.
	c.waitFor(t, isCommand(irc.RPL_ISUPPORT))
	if v, _ := c.ISupport().Get("CASEMAPPING"); v != "ascii" {
		t.Errorf("CASEMAPPING = %q, want ascii", v)
	}
}

func TestErgoNickInUse(t *testing.T) {
	addr := startErgo(t)
	connect(t, addr, "alice")
	c := connect(t, addr, "alice")

	if got := c.CurrentNick(); got != "alice_" {
		t.Errorf("CurrentNick() = %q, want alice_", got)
	}
}

func TestErgoRequiredCap(t *testing.T) {
	addr := startErgo(t)
	c := startClient(t, addr, "alice", func(c *Client) {
		c.RequireCap("ircx.test/missing")
	})

	<-c.done

	var capErr *CapError
	if !errors.As(c.err, &capErr) || capErr.Name != "ircx.test/missing" {
		t.Errorf("Run() = %v, want CapError for ircx.test/missing", c.err)
	}
}

func TestErgoTracker(t *testing.T) {
	addr := startErgo(t)
	alice := connect(t, addr, "alice")
	bob := connect(t, addr, "bob")

	alice.send(t, "JOIN", "#test")
	alice.waitFor(t, isCommand(irc.RPL_ENDOFNAMES, "alice", "#test"))
	alice.send(t, "TOPIC", "#test", "a topic")
	alice.waitFor(t, isCommand("TOPIC", "#test"))

	bob.send(t, "JOIN", "#test")
	bob.waitFor(t, isCommand(irc.RPL_ENDOFNAMES, "bob", "#test"))
	alice.waitFor(t, isCommand("JOIN", "#test"))

	bob.send(t, "NICK", "robert")
	alice.waitFor(t, isCommand("NICK", "robert"))

	alice.send(t, "MODE", "#test", "+v", "robert")
	alice.waitFor(t, isCommand("MODE", "#test"))

	ch, ok := alice.Channel("#TEST")
	if !ok {
		t.Fatalf("alice isn't tracking #test: %v", alice.Channels())
	}
	if ch.Topic != "a topic" {
		t.Errorf("Topic = %q, want %q", ch.Topic, "a topic")
	}

	// Ergo makes the channel's creator an operator.
	if got := ch.Members["alice"].Prefixes; got != "@" {
		t.Errorf("alice's prefixes = %q, want @", got)
	}
	if got := ch.Members["robert"]; got.Nick != "robert" || got.Prefixes != "+" {
		t.Errorf("robert = %+v, want voiced robert", got)
	}
	if _, ok := ch.Members["bob"]; ok {
		t.Error("bob still tracked after nick change")
	}

	// Bob's own tracker learned the channel from NAMES on join.
	if ch, ok := bob.Channel("#test"); !ok || len(ch.Members) != 2 || ch.Topic != "a topic" {
		t.Errorf("bob's view of #test = %+v, %v", ch, ok)
	}

	bob.send(t, "PART", "#test")
	alice.waitFor(t, isCommand("PART", "#test"))
	if ch, _ := alice.Channel("#test"); len(ch.Members) != 1 {
		t.Errorf("members after part = %v, want only alice", ch.Members)
	}

	alice.send(t, "PRIVMSG", "robert", "hello there")
	m := bob.waitFor(t, isCommand("PRIVMSG"))
	if m.Prefix.Name != "alice" || m.Trailing() != "hello there" {
		t.Errorf("bob got %v", m)
	}
}

// rawClient registers a plain connection with no caps, to see what a
// client without multiline support receives.
func rawClient(t *testing.T, addr, nick string) *bufio.Reader {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "NICK %s\r\nUSER %s 0 * :%s\r\n", nick, nick, nick)

	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("raw client: %v", err)
		}

		if m, err := irc.ParseMessage(line); err == nil && m.Command == irc.RPL_WELCOME {
			return r
		}
	}
}

// nextPrivmsg returns the text of the next PRIVMSG a raw client reads.
func nextPrivmsg(t *testing.T, r *bufio.Reader) string {
	t.Helper()

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("raw client: %v", err)
		}

		if m, err := irc.ParseMessage(line); err == nil && m.Command == "PRIVMSG" {
			return m.Trailing()
		}
	}
}

func TestErgoMultiline(t *testing.T) {
	addr := startErgo(t)
	alice := connect(t, addr, "alice")
	bob := connect(t, addr, "bob")
	carol := rawClient(t, addr, "carol")

	if !alice.Caps().IsEnabled(multilineCap) {
		t.Fatalf("draft/multiline not enabled: %v", alice.Caps().Enabled)
	}

	long := strings.Repeat("0123456789", 100)
	tests := []string{
		"line one\nline two\n\nline four",
		long,
		"short\n" + long,
	}

	for _, text := range tests {
		if err := alice.Privmsg(context.Background(), "bob", text); err != nil {
			t.Fatal(err)
		}

		m := bob.waitFor(t, isCommand("PRIVMSG", "bob"))
		if got := m.Trailing(); got != text {
			t.Errorf("bob got %q, want %q", got, text)
		}
		if m.Tags["msgid"] == "" {
			t.Errorf("joined message lost the batch's msgid: %v", m.Tags)
		}
	}

	// Ergo splits a batch into separate lines for clients without the
	// cap, dropping blank ones.
	if err := alice.Privmsg(context.Background(), "carol", "line one\n\nline two"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"line one", "line two"} {
		if got := nextPrivmsg(t, carol); got != want {
			t.Errorf("carol got %q, want %q", got, want)
		}
	}
}
