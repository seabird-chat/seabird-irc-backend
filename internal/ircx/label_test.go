package ircx

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/irc.v4"
)

// registerTracking registers, offering everything a send needs to learn
// its msgids, and draft/multiline when multiline is set.
func (s *fakeServer) registerTracking(multiline bool) {
	s.t.Helper()

	offered := "batch echo-message labeled-response message-tags"
	if multiline {
		offered += " draft/multiline=max-bytes=4096,max-lines=2"
	}

	s.expectRegistration()
	s.send(":srv CAP * LS :" + offered)

	// The REQ lists the caps sorted by name, whichever order they were
	// offered in.
	granted := strings.Fields(offered)
	for i, c := range granted {
		granted[i], _, _ = strings.Cut(c, "=")
	}
	req := strings.Join(slices.Sorted(slices.Values(granted)), " ")
	s.expect("CAP REQ :" + req)
	s.send(":srv CAP * ACK :" + req)
	s.expect("CAP END")
	s.send(":srv 001 nick :Welcome")
	s.nextMsg("001")
}

// echo is the server's labeled echo of our PRIVMSG to #a.
func echo(label, msgid, text string) string {
	return "@label=" + label + ";msgid=" + msgid + " :nick!user@host PRIVMSG #a :" + text
}

// expectNext fails unless the next message the handler receives is
// command, so tests can tell that nothing else was delivered first.
func (s *fakeServer) expectNext(command string) *irc.Message {
	s.t.Helper()

	select {
	case m := <-s.msgs:
		if m.Command != command {
			s.t.Fatalf("handler received %v, want %s", m, command)
		}
		return m
	case <-time.After(testTimeout):
		s.t.Fatalf("timed out waiting for %s", command)
		return nil
	}
}

type waitResult struct {
	ids []string
	err error
}

// waitAsync waits on r in the background, since the server end of the
// pipe has to keep reading while the test scripts a response.
func waitAsync(r *Receipt) <-chan waitResult {
	ch := make(chan waitResult, 1)
	go func() {
		ids, err := r.Wait(context.Background())
		ch <- waitResult{ids, err}
	}()

	return ch
}

func (s *fakeServer) result(ch <-chan waitResult) waitResult {
	s.t.Helper()

	select {
	case res := <-ch:
		return res
	case <-time.After(testTimeout):
		s.t.Fatal("timed out waiting for receipt")
		return waitResult{}
	}
}

func TestSendPrivmsgReply(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	tags := irc.Tags{"+draft/reply": "abc", "+reply": "abc"}
	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"+draft/reply": "abc", "+reply": "abc", "label": "ircx-1"},
		Command: "PRIVMSG",
		Params:  []string{"#a", "hi"},
	})

	s.send(echo("ircx-1", "m1", "hi"), ":srv 372 nick :marker")

	if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, []string{"m1"}) {
		t.Errorf("Wait() = %v, %v, want [m1], nil", res.ids, res.err)
	}

	// The echo was consumed, not delivered.
	s.expectNext("372")

	// The caller's tags aren't changed by labeling.
	if _, ok := tags["label"]; ok {
		t.Errorf("tags modified: %v", tags)
	}
}

func TestSendPrivmsgSplitLines(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	tags := irc.Tags{"+reply": "abc"}
	r, err := s.client.SendPrivmsg(context.Background(), "#a", "one\ntwo", SendOptions{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	// Only the first line replies.
	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"+reply": "abc", "label": "ircx-1"},
		Command: "PRIVMSG",
		Params:  []string{"#a", "one"},
	})
	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"label": "ircx-2"},
		Command: "PRIVMSG",
		Params:  []string{"#a", "two"},
	})

	// IDs follow send order, not the order the server answers in.
	s.send(echo("ircx-2", "m2", "two"), echo("ircx-1", "m1", "one"), ":srv 372 nick :marker")

	if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, []string{"m1", "m2"}) {
		t.Errorf("Wait() = %v, %v, want [m1 m2], nil", res.ids, res.err)
	}
	s.expectNext("372")
}

func TestSendPrivmsgMultiline(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(true)

	tags := irc.Tags{"+draft/reply": "abc", "+reply": "abc"}
	r, err := s.client.SendPrivmsg(context.Background(), "#a", "one\ntwo\nthree", SendOptions{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	// With two lines per batch, the reply and a label go on the first
	// batch's opener, and a label on the second's.
	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"+draft/reply": "abc", "+reply": "abc", "label": "ircx-1"},
		Command: "BATCH",
		Params:  []string{"+ircx1", "draft/multiline", "#a"},
	})
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, "one"))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, "two"))
	s.expectMsg(batchLine("ircx1", false))
	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"label": "ircx-2"},
		Command: "BATCH",
		Params:  []string{"+ircx2", "draft/multiline", "#a"},
	})
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx2"}, "three"))
	s.expectMsg(batchLine("ircx2", false))

	// The echo of a multiline message is a batch with the label and msgid.
	s.send(
		"@label=ircx-1;msgid=m1 :nick!user@host BATCH +e1 draft/multiline #a",
		"@batch=e1 :nick!user@host PRIVMSG #a :one",
		"@batch=e1 :nick!user@host PRIVMSG #a :two",
		":nick!user@host BATCH -e1",
		"@label=ircx-2;msgid=m2 :nick!user@host BATCH +e2 draft/multiline #a",
		"@batch=e2 :nick!user@host PRIVMSG #a :three",
		":nick!user@host BATCH -e2",
		":srv 372 nick :marker",
	)

	if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, []string{"m1", "m2"}) {
		t.Errorf("Wait() = %v, %v, want [m1 m2], nil", res.ids, res.err)
	}
	s.expectNext("372")
}

func TestSendActionReply(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	tags := irc.Tags{"+reply": "abc"}
	r, err := s.client.SendAction(context.Background(), "#a", "waves\nbows", SendOptions{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"+reply": "abc", "label": "ircx-1"},
		Command: "PRIVMSG",
		Params:  []string{"#a", "\x01ACTION waves\x01"},
	})
	s.expectMsg(&irc.Message{
		Tags:    irc.Tags{"label": "ircx-2"},
		Command: "PRIVMSG",
		Params:  []string{"#a", "\x01ACTION bows\x01"},
	})

	s.send(echo("ircx-1", "m1", "\x01ACTION waves\x01"), echo("ircx-2", "m2", "\x01ACTION bows\x01"))

	if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, []string{"m1", "m2"}) {
		t.Errorf("Wait() = %v, %v, want [m1 m2], nil", res.ids, res.err)
	}
}

func TestSendFailures(t *testing.T) {
	tests := []struct {
		name     string
		response []string
		wantCode string
		wantIDs  []string
		delivery string
	}{
		{
			name:     "numeric",
			response: []string{"@label=ircx-1 :srv 404 nick #a :Cannot send to channel"},
			wantCode: "404",
			delivery: "404",
		},
		{
			name: "numeric in a labeled-response batch",
			response: []string{
				"@label=ircx-1 :srv BATCH +w labeled-response",
				"@batch=w :srv 401 nick #a :No such nick/channel",
				":srv BATCH -w",
			},
			wantCode: "401",
			delivery: "401",
		},
		{
			name:     "fail",
			response: []string{"@label=ircx-1 :srv FAIL PRIVMSG TOO_BUSY #a :Try later"},
			wantCode: "TOO_BUSY",
			delivery: "FAIL",
		},
		{
			name: "first line sent, second rejected",
			response: []string{
				echo("ircx-1", "m1", "one"),
				"@label=ircx-2 :srv 404 nick #a :Cannot send to channel",
			},
			wantCode: "404",
			wantIDs:  []string{"m1"},
			delivery: "404",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeServer(t, Config{})
			s.registerTracking(false)

			text := "one"
			if tt.wantIDs != nil {
				text = "one\ntwo"
			}

			r, err := s.client.SendPrivmsg(context.Background(), "#a", text, SendOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ch := waitAsync(r)

			s.send(tt.response...)

			res := s.result(ch)

			var se *SendError
			if !errors.As(res.err, &se) || se.Code != tt.wantCode {
				t.Fatalf("Wait() error = %v, want SendError with code %s", res.err, tt.wantCode)
			}
			if !reflect.DeepEqual(res.ids, tt.wantIDs) {
				t.Errorf("Wait() ids = %v, want %v", res.ids, tt.wantIDs)
			}

			// The rejection is still delivered to the handler.
			s.expectNext(tt.delivery)
		})
	}
}

func TestSendAck(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.send("@label=ircx-1 :srv ACK", ":srv 372 nick :marker")

	if res := s.result(ch); res.err != nil || len(res.ids) != 0 {
		t.Errorf("Wait() = %v, %v, want no IDs and no error", res.ids, res.err)
	}
	s.expectNext("372")
}

func TestSendNoResponse(t *testing.T) {
	s := newFakeServer(t, Config{Nick: "nick", User: "user", Name: "Real Name", ResponseTimeout: 50 * time.Millisecond})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.expectMsg(&irc.Message{Tags: irc.Tags{"label": "ircx-1"}, Command: "PRIVMSG", Params: []string{"#a", "hi"}})

	if res := s.result(ch); !errors.Is(res.err, ErrNoResponse) {
		t.Errorf("Wait() error = %v, want ErrNoResponse", res.err)
	}

	// A late response is ignored, though the echo is still consumed.
	s.send(echo("ircx-1", "m1", "hi"), ":srv 372 nick :marker")
	s.expectNext("372")
}

func TestSendClosed(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.expectMsg(&irc.Message{Tags: irc.Tags{"label": "ircx-1"}, Command: "PRIVMSG", Params: []string{"#a", "hi"}})
	s.cancel()

	if res := s.result(ch); !errors.Is(res.err, ErrClosed) {
		t.Errorf("Wait() error = %v, want ErrClosed", res.err)
	}
}

func TestSendWaitContext(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Wait() error = %v, want context.Canceled", err)
	}
}

func TestSendTagsTooLong(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	tags := irc.Tags{"+reply": strings.Repeat("x", maxClientTagsLen)}
	_, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{Tags: tags})
	if !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("SendPrivmsg() error = %v, want ErrInvalidMessage", err)
	}

	// Nothing was written for the failed send, so the next one is the
	// first line the server sees, and it still works.
	r, err := s.client.SendPrivmsg(context.Background(), "#a", "next", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	m := irc.MustParseMessage(s.readLine())
	if m.Command != "PRIVMSG" || m.Trailing() != "next" {
		t.Fatalf("client sent %v, want PRIVMSG with text next", m)
	}

	s.send(echo(m.Tags["label"], "m1", "next"))
	if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, []string{"m1"}) {
		t.Errorf("Wait() = %v, %v, want [m1], nil", res.ids, res.err)
	}
}

func TestSendWithoutTracking(t *testing.T) {
	tests := []struct {
		name    string
		offered string
		tags    irc.Tags
	}{
		{
			name:    "no caps",
			offered: "",
			tags:    nil,
		},
		{
			name:    "message-tags only",
			offered: "message-tags",
			tags:    irc.Tags{"+reply": "abc"},
		},
		{
			name:    "no labeled-response",
			offered: "batch echo-message message-tags",
			tags:    irc.Tags{"+reply": "abc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeServer(t, Config{})
			s.expectRegistration()
			s.send(":srv CAP * LS :" + tt.offered)
			if tt.offered != "" {
				req := "CAP REQ :" + tt.offered
				if !strings.Contains(tt.offered, " ") {
					req = "CAP REQ " + tt.offered
				}
				s.expect(req)
				s.send(":srv CAP * ACK :" + tt.offered)
			}
			s.expect("CAP END")
			s.send(":srv 001 nick :Welcome")
			s.nextMsg("001")

			opts := SendOptions{Tags: irc.Tags{"+reply": "abc"}}
			r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", opts)
			if err != nil {
				t.Fatal(err)
			}
			ch := waitAsync(r)

			// Tags go out only with message-tags, and nothing is labeled.
			want := &irc.Message{Tags: tt.tags, Command: "PRIVMSG", Params: []string{"#a", "hi"}}
			s.expectMsg(want)

			// Without labels, Wait only waits for the server to catch up.
			ping := s.readLine()
			token, ok := strings.CutPrefix(ping, "PING ")
			if !ok {
				t.Fatalf("client sent %q, want PING", ping)
			}
			s.send(":srv PONG srv " + token)

			if res := s.result(ch); res.err != nil || len(res.ids) != 0 {
				t.Errorf("Wait() = %v, %v, want no IDs and no error", res.ids, res.err)
			}
		})
	}
}

func TestOwnEchoesAreDropped(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	// Echoes without a label, such as those of messages sent with Send or
	// from another connection, never reach the handler. Other people's
	// messages and our own non-message lines do.
	s.send(
		":nick!user@host PRIVMSG #a :echoed",
		":NICK!user@host NOTICE #a :echoed notice",
		":other!user@host PRIVMSG #a :hello",
		":nick!user@host JOIN #a",
	)

	m := s.expectNext("PRIVMSG")
	if m.Prefix.Name != "other" {
		t.Errorf("delivered PRIVMSG from %q, want other", m.Prefix.Name)
	}
	s.expectNext("JOIN")
}

func TestOwnEchoesWithoutEchoMessage(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	// Without echo-message a message from our nick isn't an echo.
	s.send(":nick!user@host PRIVMSG nick :note to self")
	s.expectNext("PRIVMSG")
}

func TestSendServerNotice(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	// A throttle notice and a rejection, but no echo of ours.
	s.send(
		"@label=ircx-1 :srv BATCH +w labeled-response",
		"@batch=w :srv NOTICE nick :slow down",
		"@batch=w :srv 404 nick #a :Cannot send to channel",
		":srv BATCH -w",
	)

	res := s.result(ch)

	var se *SendError
	if !errors.As(res.err, &se) || se.Code != "404" || len(res.ids) != 0 {
		t.Errorf("Wait() = %v, %v, want a SendError with code 404 and no IDs", res.ids, res.err)
	}

	// Neither is an echo, so both reach the handler.
	s.expectNext("NOTICE")
	s.expectNext("404")
}

func TestSendLoneServerNotice(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.send("@label=ircx-1;msgid=notmine :srv NOTICE nick :slow down")

	// The notice isn't our echo, so it gives no ID, and isn't swallowed.
	if res := s.result(ch); res.err != nil || len(res.ids) != 0 {
		t.Errorf("Wait() = %v, %v, want no IDs and no error", res.ids, res.err)
	}
	m := s.expectNext("NOTICE")
	if m.Prefix.Name != "srv" {
		t.Errorf("delivered NOTICE from %q, want srv", m.Prefix.Name)
	}
}

func TestSendEchoAndRejection(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	// The echo comes first, but the rejection after it still counts.
	s.send(
		"@label=ircx-1 :srv BATCH +w labeled-response",
		"@batch=w;msgid=m1 :NICK!user@host PRIVMSG #a :hi",
		"@batch=w :srv 404 nick #a :Cannot send to channel",
		":srv BATCH -w",
	)

	res := s.result(ch)

	var se *SendError
	if !errors.As(res.err, &se) || !reflect.DeepEqual(res.ids, []string{"m1"}) {
		t.Errorf("Wait() = %v, %v, want [m1] and a SendError", res.ids, res.err)
	}

	// Only the rejection is delivered.
	s.expectNext("404")
}

func TestSendMissingMsgids(t *testing.T) {
	tests := []struct {
		name    string
		msgids  [2]string
		wantIDs []string
	}{
		{"first part has none", [2]string{"", "m2"}, []string{"m2"}},
		{"second part has none", [2]string{"m1", ""}, []string{"m1"}},
		{"both have one", [2]string{"m1", "m2"}, []string{"m1", "m2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeServer(t, Config{})
			s.registerTracking(false)

			r, err := s.client.SendPrivmsg(context.Background(), "#a", "one\ntwo", SendOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ch := waitAsync(r)

			for i, label := range []string{"ircx-1", "ircx-2"} {
				line := "@label=" + label + " :nick!user@host PRIVMSG #a :text"
				if tt.msgids[i] != "" {
					line = echo(label, tt.msgids[i], "text")
				}
				s.send(line)
			}

			// IDs are only listed for parts that have one.
			if res := s.result(ch); res.err != nil || !reflect.DeepEqual(res.ids, tt.wantIDs) {
				t.Errorf("Wait() = %v, %v, want %v, nil", res.ids, res.err, tt.wantIDs)
			}
		})
	}
}

func TestSendRejectionOverNoResponse(t *testing.T) {
	s := newFakeServer(t, Config{Nick: "nick", User: "user", Name: "Real Name", ResponseTimeout: 50 * time.Millisecond})
	s.registerTracking(false)

	r, err := s.client.SendPrivmsg(context.Background(), "#a", "one\ntwo", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ch := waitAsync(r)

	s.expectMsg(&irc.Message{Tags: irc.Tags{"label": "ircx-1"}, Command: "PRIVMSG", Params: []string{"#a", "one"}})
	s.expectMsg(&irc.Message{Tags: irc.Tags{"label": "ircx-2"}, Command: "PRIVMSG", Params: []string{"#a", "two"}})

	// The first line is never answered, but the second is rejected.
	s.send("@label=ircx-2 :srv 404 nick #a :Cannot send to channel")

	var se *SendError
	if res := s.result(ch); !errors.As(res.err, &se) {
		t.Errorf("Wait() error = %v, want a SendError", res.err)
	}
}

func TestSendAfterRunEnds(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerTracking(false)

	// A send still waiting when Run ends is told right away, even by a
	// Wait that starts after.
	r, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.expectMsg(&irc.Message{Tags: irc.Tags{"label": "ircx-1"}, Command: "PRIVMSG", Params: []string{"#a", "hi"}})

	s.cancel()
	_ = s.wait()

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := r.Wait(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Wait() error = %v, want ErrClosed", err)
	}

	// New sends fail instead of waiting on a client that's gone.
	if _, err := s.client.SendPrivmsg(context.Background(), "#a", "hi", SendOptions{}); !errors.Is(err, ErrClosed) {
		t.Errorf("SendPrivmsg() error = %v, want ErrClosed", err)
	}
	if _, err := s.client.SendAction(context.Background(), "#a", "waves", SendOptions{}); !errors.Is(err, ErrClosed) {
		t.Errorf("SendAction() error = %v, want ErrClosed", err)
	}
}
