package ircx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx/sasl"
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
        "%s":
            tls:
                cert: %s
                key: %s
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
accounts:
    authentication-enabled: true
    registration:
        enabled: true
        allow-before-connect: true
        email-verification:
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
// ends, and returns its plaintext address.
func startErgo(t *testing.T) string {
	t.Helper()

	addr, _ := startErgoTLS(t)
	return addr
}

// startErgoTLS is startErgo, also returning the address of a TLS
// listener with a self-signed certificate.
func startErgoTLS(t *testing.T) (addr, tlsAddr string) {
	t.Helper()

	bin := ergoBinary(t)
	dir := t.TempDir()

	addr, tlsAddr = freeAddr(t), freeAddr(t)

	_, certPEM, keyPEM := selfSignedCert(t, "ircx.test")
	certFile := filepath.Join(dir, "server.pem")
	keyFile := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	conf := filepath.Join(dir, "ircd.yaml")
	config := fmt.Appendf(nil, ergoConfig, addr, tlsAddr, certFile, keyFile)
	if err := os.WriteFile(conf, config, 0o644); err != nil {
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
			return addr, tlsAddr
		}

		if time.Now().After(deadline) {
			t.Fatalf("ergo didn't start listening on %s: %v\n%s", addr, err, logs.String())
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// freeAddr returns a local address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()

	return lis.Addr().String()
}

// selfSignedCert returns a new certificate for name, along with it and
// its key PEM-encoded.
func selfSignedCert(t *testing.T, name string) (tls.Certificate, []byte, []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	return cert, certPEM, keyPEM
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

	return startClientConfig(t, "irc://"+addr, Dialer{}, Config{Nick: nick}, setup...)
}

// startClientConfig dials url with d and starts a client with cfg,
// filling in everything but its nick and SASL.
func startClientConfig(t *testing.T, url string, d Dialer, cfg Config, setup ...func(*Client)) *liveClient {
	t.Helper()

	nick := cfg.Nick

	ctx, cancel := context.WithCancel(context.Background())

	nc, err := d.Dial(ctx, url)
	if err != nil {
		t.Fatal(err)
	}

	lc := &liveClient{
		msgs: make(chan *irc.Message, 1000),
		done: make(chan struct{}),
	}

	cfg.User = nick
	cfg.Name = "ircx test"

	// A short interval keeps tests fast, while the ping-based limit still
	// runs against a real server.
	cfg.SendInterval = time.Millisecond

	cfg.Handler = HandlerFunc(func(_ context.Context, _ *Client, m *irc.Message) {
		lc.msgs <- m
	})

	// Logged lines are only shown when the test fails.
	cfg.TraceRead = func(m *irc.Message, err error) {
		if err == nil {
			t.Logf("%s <-- %s", nick, m)
		}
	}
	cfg.TraceWrite = func(m *irc.Message, err error) {
		t.Logf("%s --> %s", nick, m)
	}

	lc.Client = NewClient(nc, cfg)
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

func TestErgoSASL(t *testing.T) {
	addr := startErgo(t)

	// Register an account, then log in to it on a new connection.
	alice := connect(t, addr, "alice")
	alice.send(t, "PRIVMSG", "NickServ", "REGISTER hunter22")
	alice.waitFor(t, func(m *irc.Message) bool {
		return m.Command == "NOTICE" && strings.Contains(m.Trailing(), "logged in")
	})

	c := startClientConfig(t, "irc://"+addr, Dialer{}, Config{
		Nick: "other",
		SASL: sasl.NewPlainClient("", "alice", "hunter22"),
	})
	m := c.waitFor(t, isCommand(irc.RPL_LOGGEDIN))
	if len(m.Params) < 3 || m.Params[2] != "alice" {
		t.Errorf("logged in as %v, want alice", m.Params)
	}
	c.waitFor(t, isCommand(irc.RPL_WELCOME))

	bad := startClientConfig(t, "irc://"+addr, Dialer{}, Config{
		Nick: "bad",
		SASL: sasl.NewPlainClient("", "alice", "wrong"),
	})
	<-bad.done

	var saslErr *SASLError
	if !errors.As(bad.err, &saslErr) || saslErr.Code != irc.ERR_SASLFAIL {
		t.Errorf("Run() = %v, want a 904 SASLError", bad.err)
	}
}

func TestErgoSASLExternal(t *testing.T) {
	addr, tlsAddr := startErgoTLS(t)

	// Ergo's certificate is self-signed, so only the client's is checked.
	cert, _, _ := selfSignedCert(t, "alice")
	d := Dialer{TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	url := "ircs+unsafe://" + tlsAddr

	// Registering while presenting a certificate adds it to the account.
	alice := startClientConfig(t, url, d, Config{Nick: "alice"})
	alice.waitFor(t, isCommand(irc.RPL_WELCOME))
	alice.send(t, "PRIVMSG", "NickServ", "REGISTER hunter22")
	alice.waitFor(t, func(m *irc.Message) bool {
		return m.Command == "NOTICE" && strings.Contains(m.Trailing(), "logged in")
	})

	c := startClientConfig(t, url, d, Config{Nick: "other", SASL: sasl.NewExternalClient("")})
	m := c.waitFor(t, isCommand(irc.RPL_LOGGEDIN))
	if len(m.Params) < 3 || m.Params[2] != "alice" {
		t.Errorf("logged in as %v, want alice", m.Params)
	}

	// Without the certificate, EXTERNAL has nothing to go on.
	bad := startClientConfig(t, "irc://"+addr, Dialer{}, Config{Nick: "bad", SASL: sasl.NewExternalClient("")})
	<-bad.done

	var saslErr *SASLError
	if !errors.As(bad.err, &saslErr) {
		t.Errorf("Run() = %v, want a SASLError", bad.err)
	}
}

// waitReceipt waits on r with a test deadline.
func waitReceipt(t *testing.T, r *Receipt) ([]string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	return r.Wait(ctx)
}

// ownMessages returns the PRIVMSGs and NOTICEs lc's handler has received
// from lc's own nick.
func (lc *liveClient) ownMessages(t *testing.T) []*irc.Message {
	t.Helper()

	// Everything the server sent before answering has been handled.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := lc.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	var own []*irc.Message
	for {
		select {
		case m := <-lc.msgs:
			if isText(m) && m.Prefix.Name == lc.CurrentNick() {
				own = append(own, m)
			}
		default:
			return own
		}
	}
}

func TestErgoReply(t *testing.T) {
	addr := startErgo(t)
	alice := connect(t, addr, "alice")
	bob := connect(t, addr, "bob")

	for _, c := range []*liveClient{alice, bob} {
		if !c.tracking() {
			t.Fatalf("sends aren't tracked: %v", c.Caps().Enabled)
		}

		c.send(t, "JOIN", "#test")
		c.waitFor(t, isCommand(irc.RPL_ENDOFNAMES, c.CurrentNick(), "#test"))
	}

	ctx := context.Background()

	r, err := alice.SendPrivmsg(ctx, "#test", "hello", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := waitReceipt(t, r)
	if err != nil || len(ids) != 1 || ids[0] == "" {
		t.Fatalf("Wait() = %v, %v, want one ID", ids, err)
	}

	m := bob.waitFor(t, isCommand("PRIVMSG", "#test"))
	if got := m.Tags["msgid"]; got != ids[0] {
		t.Errorf("bob saw msgid %q, alice was told %q", got, ids[0])
	}

	// Bob replies to alice's message in a channel, then she replies to
	// his in private.
	reply := SendOptions{Tags: irc.Tags{"+draft/reply": ids[0], "+reply": ids[0]}}
	r, err = bob.SendPrivmsg(ctx, "#test", "hi alice", reply)
	if err != nil {
		t.Fatal(err)
	}
	bobIDs, err := waitReceipt(t, r)
	if err != nil || len(bobIDs) != 1 {
		t.Fatalf("Wait() = %v, %v, want one ID", bobIDs, err)
	}

	m = alice.waitFor(t, isCommand("PRIVMSG", "#test"))
	if m.Tags["msgid"] != bobIDs[0] || m.Tags["+reply"] != ids[0] || m.Tags["+draft/reply"] != ids[0] {
		t.Errorf("alice got tags %v, want msgid %s replying to %s", m.Tags, bobIDs[0], ids[0])
	}

	reply = SendOptions{Tags: irc.Tags{"+reply": bobIDs[0]}}
	r, err = alice.SendAction(ctx, "bob", "waves\nbows", reply)
	if err != nil {
		t.Fatal(err)
	}
	ids, err = waitReceipt(t, r)
	if err != nil || len(ids) != 2 {
		t.Fatalf("Wait() = %v, %v, want two IDs", ids, err)
	}

	for i, want := range []string{"\x01ACTION waves\x01", "\x01ACTION bows\x01"} {
		m = bob.waitFor(t, isCommand("PRIVMSG", "bob"))
		if m.Trailing() != want || m.Tags["msgid"] != ids[i] {
			t.Errorf("bob got %q with msgid %q, want %q with %q", m.Trailing(), m.Tags["msgid"], want, ids[i])
		}

		wantReply := ""
		if i == 0 {
			wantReply = bobIDs[0]
		}
		if got := m.Tags["+reply"]; got != wantReply {
			t.Errorf("line %d replies to %q, want %q", i, got, wantReply)
		}
	}

	// Neither client's handler was handed an echo of its own messages.
	for _, c := range []*liveClient{alice, bob} {
		if own := c.ownMessages(t); len(own) != 0 {
			t.Errorf("%s was delivered its own messages: %v", c.CurrentNick(), own)
		}
	}
}

func TestErgoReplyMultiline(t *testing.T) {
	addr := startErgo(t)
	alice := connect(t, addr, "alice")
	bob := connect(t, addr, "bob")

	for _, c := range []*liveClient{alice, bob} {
		c.send(t, "JOIN", "#test")
		c.waitFor(t, isCommand(irc.RPL_ENDOFNAMES, c.CurrentNick(), "#test"))
	}

	ctx := context.Background()

	r, err := alice.SendPrivmsg(ctx, "#test", "first", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := waitReceipt(t, r)
	if err != nil || len(first) != 1 {
		t.Fatalf("Wait() = %v, %v, want one ID", first, err)
	}
	bob.waitFor(t, isCommand("PRIVMSG", "#test"))

	// A reply sent as one batch carries its tags on the BATCH line, which
	// is where the joined message gets them from.
	reply := SendOptions{Tags: irc.Tags{"+draft/reply": first[0], "+reply": first[0]}}
	r, err = bob.SendPrivmsg(ctx, "#test", "line one\nline two", reply)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := waitReceipt(t, r)
	if err != nil || len(ids) != 1 {
		t.Fatalf("Wait() = %v, %v, want one ID", ids, err)
	}

	m := alice.waitFor(t, isCommand("PRIVMSG", "#test"))
	if m.Trailing() != "line one\nline two" || m.Tags["msgid"] != ids[0] || m.Tags["+reply"] != first[0] {
		t.Errorf("alice got %q with tags %v, want msgid %s replying to %s", m.Trailing(), m.Tags, ids[0], first[0])
	}

	if own := bob.ownMessages(t); len(own) != 0 {
		t.Errorf("bob was delivered his own multiline echo: %v", own)
	}
}

func TestErgoSendFailures(t *testing.T) {
	addr := startErgo(t)
	alice := connect(t, addr, "alice")
	connect(t, addr, "bob").send(t, "JOIN", "#closed")

	ctx := context.Background()

	tests := []struct {
		name   string
		target string
		text   string
		code   string
	}{
		{"no such nick", "nobody", "hello", irc.ERR_NOSUCHNICK},
		{"no such channel", "#nowhere", "hello", irc.ERR_NOSUCHCHANNEL},
		{"cannot send to channel", "#closed", "hello", irc.ERR_CANNOTSENDTOCHAN},
		{"multiline", "#closed", "hello\nthere", irc.ERR_CANNOTSENDTOCHAN},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := alice.SendPrivmsg(ctx, tt.target, tt.text, SendOptions{})
			if err != nil {
				t.Fatal(err)
			}

			ids, err := waitReceipt(t, r)

			var se *SendError
			if !errors.As(err, &se) || se.Code != tt.code {
				t.Errorf("Wait() = %v, %v, want a SendError with code %s", ids, err, tt.code)
			}
		})
	}
}
