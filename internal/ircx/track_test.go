package ircx

import (
	"reflect"
	"testing"
)

func TestTracker(t *testing.T) {
	s := newFakeServer(t, Config{})
	s.register()

	step := func(line, command string) {
		t.Helper()
		s.send(line)
		s.nextMsg(command)
	}

	members := func(name string) map[string]Member {
		t.Helper()
		ch, ok := s.client.Channel(name)
		if !ok {
			t.Fatalf("Channel(%q) not found", name)
		}
		return ch.Members
	}

	step(":nick!u@h JOIN #Chan", "JOIN")
	step(":srv 332 nick #chan :the topic", "332")
	step(":srv 353 nick = #chan :@+nick +Voice op!u@h", "353")

	ch, ok := s.client.Channel("#CHAN")
	if !ok || ch.Name != "#Chan" || ch.Topic != "the topic" {
		t.Fatalf("Channel(#CHAN) = %+v, %v", ch, ok)
	}

	want := map[string]Member{
		"nick":  {Nick: "nick", Prefixes: "@+"},
		"voice": {Nick: "Voice", Prefixes: "+"},
		"op":    {Nick: "op"},
	}
	if got := members("#chan"); !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}

	// +k takes an argument, which mustn't be mistaken for a nick.
	step(":op!u@h MODE #chan +ko-v key op Voice", "MODE")
	step(":Voice!u@h NICK :Loud", "NICK")
	step(":someone!u@h JOIN #chan", "JOIN")
	step(":someone!u@h PART #chan", "PART")
	step(":op!u@h TOPIC #chan :new topic", "TOPIC")

	want = map[string]Member{
		"nick": {Nick: "nick", Prefixes: "@+"},
		"loud": {Nick: "Loud"},
		"op":   {Nick: "op", Prefixes: "@"},
	}
	if got := members("#chan"); !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}

	step(":nick!u@h JOIN #other", "JOIN")
	step(":op!u@h QUIT :bye", "QUIT")
	if _, ok := members("#chan")["op"]; ok {
		t.Error("op still a member after QUIT")
	}

	step(":op!u@h KICK #chan nick :out", "KICK")

	var names []string
	for _, ch := range s.client.Channels() {
		names = append(names, ch.Name)
	}
	if !reflect.DeepEqual(names, []string{"#other"}) {
		t.Errorf("Channels() = %v, want [#other]", names)
	}
}

func TestFold(t *testing.T) {
	tests := []struct {
		casemapping string
		want        string
	}{
		{"ascii", "abc[]\\^"},
		{"rfc1459", "abc{}|~"},
		{"rfc1459-strict", "abc{}|^"},
		{"", "abc{}|~"},
	}

	for _, tt := range tests {
		is := ISupport{}
		if tt.casemapping != "" {
			is["CASEMAPPING"] = tt.casemapping
		}

		if got := foldFunc(is)("ABC[]\\^"); got != tt.want {
			t.Errorf("fold with %q = %q, want %q", tt.casemapping, got, tt.want)
		}
	}
}
