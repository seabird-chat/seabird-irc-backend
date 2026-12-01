package ircx

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/irc.v4"
)

// collect feeds lines through a batcher and returns what it delivers.
func collect(t *testing.T, b *batcher, lines ...string) []string {
	t.Helper()

	var out []string
	for _, line := range lines {
		for _, m := range b.handle(irc.MustParseMessage(line)) {
			// Tags are dropped so the order they serialize in doesn't
			// matter.
			m = m.Copy()
			m.Tags = nil
			out = append(out, m.String())
		}
	}

	return out
}

func TestBatcher(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{
			name: "unclaimed batch is replayed",
			lines: []string{
				":srv BATCH +1 netsplit a b",
				"@batch=1 :x!u@h QUIT :a b",
				"@batch=1 :y!u@h QUIT :a b",
				":srv BATCH -1",
			},
			want: []string{":x!u@h QUIT :a b", ":y!u@h QUIT :a b"},
		},
		{
			name: "multiline is joined",
			lines: []string{
				"@msgid=abc :a!u@h BATCH +2 draft/multiline #chan",
				"@batch=2 :a!u@h PRIVMSG #chan :one",
				"@batch=2 :a!u@h PRIVMSG #chan :two",
				"@batch=2;draft/multiline-concat :a!u@h PRIVMSG #chan : more",
				":a!u@h BATCH -2",
			},
			want: []string{":a!u@h PRIVMSG #chan :one\ntwo more"},
		},
		{
			name: "nested batch ends up in its parent",
			lines: []string{
				":srv BATCH +outer chathistory #chan",
				"@batch=outer :a!u@h BATCH +inner draft/multiline #chan",
				"@batch=inner :a!u@h PRIVMSG #chan one",
				"@batch=inner :a!u@h PRIVMSG #chan two",
				"@batch=outer :a!u@h BATCH -inner",
				"@batch=outer :b!u@h PRIVMSG #chan three",
				":srv BATCH -outer",
			},
			want: []string{
				":a!u@h PRIVMSG #chan one\ntwo",
				":b!u@h PRIVMSG #chan three",
			},
		},
		{
			name:  "unknown batch ref passes through",
			lines: []string{"@batch=nope :a!u@h PRIVMSG #chan hi"},
			want:  []string{":a!u@h PRIVMSG #chan hi"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBatcher()
			b.handlers[multilineCap] = joinMultiline

			if got := collect(t, &b, tt.lines...); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("delivered %q, want %q", got, tt.want)
			}
		})
	}
}

func TestJoinMultilineTags(t *testing.T) {
	b := newBatcher()
	b.handlers[multilineCap] = joinMultiline

	var got []*irc.Message
	for _, line := range []string{
		"@msgid=abc;+reply=def;time=2026-01-01T00:00:00Z :a!u@h BATCH +1 draft/multiline #chan",
		"@batch=1 :a!u@h PRIVMSG #chan one",
		":a!u@h BATCH -1",
	} {
		got = append(got, b.handle(irc.MustParseMessage(line))...)
	}

	want := irc.Tags{"msgid": "abc", "+reply": "def", "time": "2026-01-01T00:00:00Z"}
	if len(got) != 1 || !reflect.DeepEqual(got[0].Tags, want) {
		t.Errorf("got %v, want one message tagged %v", got, want)
	}
}

func TestWrap(t *testing.T) {
	tests := []struct {
		line string
		max  int
		want []string
	}{
		{"", 10, nil},
		{"short", 10, []string{"short"}},
		{"hello there world", 11, []string{"hello", "there world"}},
		{"abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"ééé", 3, []string{"é", "é", "é"}},
	}

	for _, tt := range tests {
		if got := wrap(tt.line, tt.max); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("wrap(%q, %d) = %q, want %q", tt.line, tt.max, got, tt.want)
		}
	}
}

func TestSplitBytes(t *testing.T) {
	tests := []struct {
		line string
		max  int
		want []string
	}{
		{"", 10, []string{""}},
		{"hello there", 6, []string{"hello ", "there"}},
		{"aéb", 3, []string{"aé", "b"}},
	}

	for _, tt := range tests {
		if got := splitBytes(tt.line, tt.max); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("splitBytes(%q, %d) = %q, want %q", tt.line, tt.max, got, tt.want)
		}
	}
}

// registerMultiline registers, offering batch and draft/multiline with
// the given cap value.
func (s *fakeServer) registerMultiline(value string) {
	s.t.Helper()

	s.expectRegistration()
	s.send(":srv CAP * LS :batch draft/multiline=" + value)
	s.expect("CAP REQ :batch draft/multiline")
	s.send(":srv CAP * ACK :batch draft/multiline")
	s.expect("CAP END")
	s.send(":srv 001 nick :Welcome")
	s.nextMsg("001")
}

// expectMsg reads the next line and compares it to want, ignoring the
// order tags were serialized in.
func (s *fakeServer) expectMsg(want *irc.Message) {
	s.t.Helper()

	line := s.readLine()
	got := irc.MustParseMessage(line)

	if want.Tags == nil {
		want.Tags = irc.Tags{}
	}

	if got.Command != want.Command || !reflect.DeepEqual(got.Params, want.Params) || !reflect.DeepEqual(got.Tags, want.Tags) {
		s.t.Fatalf("client sent %q, want %q", line, want.String())
	}
}

func privmsg(tags irc.Tags, text string) *irc.Message {
	return &irc.Message{Tags: tags, Command: "PRIVMSG", Params: []string{"#a", text}}
}

func batchLine(ref string, open bool) *irc.Message {
	if open {
		return &irc.Message{Command: "BATCH", Params: []string{"+" + ref, "draft/multiline", "#a"}}
	}

	return &irc.Message{Command: "BATCH", Params: []string{"-" + ref}}
}

func TestPrivmsgWithoutMultiline(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	ctx := context.Background()
	if err := s.client.Privmsg(ctx, "#a", "one\r\n\ntwo"); err != nil {
		t.Fatal(err)
	}

	s.expect("PRIVMSG #a one")
	s.expect("PRIVMSG #a two")

	// "nick" and "#a" leave 416 bytes per line.
	long := strings.TrimSpace(strings.Repeat("word ", 100))
	if err := s.client.Privmsg(ctx, "#a", long); err != nil {
		t.Fatal(err)
	}

	var got []string
	for range 2 {
		text, ok := strings.CutPrefix(s.readLine(), "PRIVMSG #a :")
		if !ok || len(text) > 416 || strings.HasSuffix(text, " ") || strings.HasSuffix(text, "wor") {
			t.Fatalf("bad wrapped line %q", text)
		}
		got = append(got, text)
	}
	if joined := strings.Join(got, " "); joined != long {
		t.Errorf("wrapped lines rejoin to %q", joined)
	}

	if err := s.client.Action(ctx, "#a", "waves\nbows"); err != nil {
		t.Fatal(err)
	}
	s.expect("PRIVMSG #a :\x01ACTION waves\x01")
	s.expect("PRIVMSG #a :\x01ACTION bows\x01")

	if err := s.client.Privmsg(ctx, "#a", "\n"); err == nil {
		t.Error("Privmsg with only blank lines succeeded")
	}
}

func TestPrivmsgMultiline(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerMultiline("max-bytes=4096,max-lines=2")

	ctx := context.Background()

	// A single short line doesn't need a batch.
	if err := s.client.Privmsg(ctx, "#a", "hi"); err != nil {
		t.Fatal(err)
	}
	s.expect("PRIVMSG #a hi")

	// Three lines with a limit of two take two batches. Blank lines are
	// kept inside a batch.
	if err := s.client.Privmsg(ctx, "#a", "one\n\nthree"); err != nil {
		t.Fatal(err)
	}
	s.expectMsg(batchLine("ircx1", true))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, "one"))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, ""))
	s.expectMsg(batchLine("ircx1", false))
	s.expectMsg(batchLine("ircx2", true))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx2"}, "three"))
	s.expectMsg(batchLine("ircx2", false))

	// A line too long for the wire is split and marked for concat.
	long := strings.Repeat("x", 500)
	if err := s.client.Privmsg(ctx, "#a", long); err != nil {
		t.Fatal(err)
	}
	s.expectMsg(batchLine("ircx3", true))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx3"}, long[:416]))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx3", "draft/multiline-concat": ""}, long[416:]))
	s.expectMsg(batchLine("ircx3", false))
}

func TestPrivmsgMultilineMaxBytes(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.registerMultiline("max-bytes=10")

	if err := s.client.Privmsg(context.Background(), "#a", "abcd\nefgh\nij"); err != nil {
		t.Fatal(err)
	}

	// Each line counts its length plus a newline, so two fit in 10.
	s.expectMsg(batchLine("ircx1", true))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, "abcd"))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx1"}, "efgh"))
	s.expectMsg(batchLine("ircx1", false))
	s.expectMsg(batchLine("ircx2", true))
	s.expectMsg(privmsg(irc.Tags{"batch": "ircx2"}, "ij"))
	s.expectMsg(batchLine("ircx2", false))
}
