package ircx

import (
	"maps"
	"slices"
	"strings"

	"gopkg.in/irc.v4"
)

// Channel is a snapshot of a joined channel.
type Channel struct {
	Name  string
	Topic string

	// Members is keyed by casefolded nick; use Client.Fold to look one
	// up.
	Members map[string]Member
}

type Member struct {
	Nick string

	// Prefixes holds the member's channel prefixes, such as "@+", highest
	// first.
	Prefixes string
}

func (ch *Channel) clone() Channel {
	ret := *ch
	ret.Members = maps.Clone(ch.Members)
	return ret
}

// tracker follows the channels we're in and their members. Callers hold
// the client lock.
type tracker struct {
	// channels is keyed by casefolded name.
	channels map[string]*Channel
}

func newTracker() tracker {
	return tracker{channels: make(map[string]*Channel)}
}

// handle updates state from m. self is our nick before m is applied.
func (t *tracker) handle(m *irc.Message, self string, is ISupport) {
	fold := foldFunc(is)

	nick := ""
	if m.Prefix != nil {
		nick = m.Prefix.Name
	}
	isSelf := fold(nick) == fold(self)

	switch m.Command {
	case "JOIN":
		if len(m.Params) < 1 {
			return
		}

		if isSelf {
			t.channels[fold(m.Params[0])] = &Channel{
				Name:    m.Params[0],
				Members: make(map[string]Member),
			}
		}

		if ch := t.channels[fold(m.Params[0])]; ch != nil {
			ch.Members[fold(nick)] = Member{Nick: nick}
		}

	case "PART":
		if len(m.Params) < 1 {
			return
		}

		t.remove(fold, m.Params[0], nick, isSelf)

	case "KICK":
		if len(m.Params) < 2 {
			return
		}

		target := m.Params[1]
		t.remove(fold, m.Params[0], target, fold(target) == fold(self))

	case "QUIT":
		for _, ch := range t.channels {
			delete(ch.Members, fold(nick))
		}

	case "NICK":
		if len(m.Params) < 1 {
			return
		}

		for _, ch := range t.channels {
			mem, ok := ch.Members[fold(nick)]
			if !ok {
				continue
			}

			delete(ch.Members, fold(nick))
			mem.Nick = m.Params[0]
			ch.Members[fold(mem.Nick)] = mem
		}

	case "TOPIC":
		if len(m.Params) < 2 {
			return
		}

		if ch := t.channels[fold(m.Params[0])]; ch != nil {
			ch.Topic = m.Params[1]
		}

	case irc.RPL_TOPIC:
		if len(m.Params) < 3 {
			return
		}

		if ch := t.channels[fold(m.Params[1])]; ch != nil {
			ch.Topic = m.Params[2]
		}

	case irc.RPL_NOTOPIC:
		if len(m.Params) < 2 {
			return
		}

		if ch := t.channels[fold(m.Params[1])]; ch != nil {
			ch.Topic = ""
		}

	case irc.RPL_NAMREPLY:
		if len(m.Params) < 4 {
			return
		}

		ch := t.channels[fold(m.Params[2])]
		if ch == nil {
			return
		}

		_, symbols := prefixes(is)
		for _, name := range strings.Fields(m.Params[3]) {
			rest := strings.TrimLeft(name, symbols)

			// With userhost-in-names, names are full nick!user@host masks.
			nick, _, _ := strings.Cut(rest, "!")

			ch.Members[fold(nick)] = Member{
				Nick:     nick,
				Prefixes: sortPrefixes(name[:len(name)-len(rest)], symbols),
			}
		}

	case "MODE":
		t.mode(m, fold, is)
	}
}

func (t *tracker) remove(fold func(string) string, channel, nick string, isSelf bool) {
	if isSelf {
		delete(t.channels, fold(channel))
		return
	}

	if ch := t.channels[fold(channel)]; ch != nil {
		delete(ch.Members, fold(nick))
	}
}

// mode applies prefix mode changes, like +o, to channel members. Other
// modes are only parsed far enough to know which take an argument.
func (t *tracker) mode(m *irc.Message, fold func(string) string, is ISupport) {
	if len(m.Params) < 2 {
		return
	}

	ch := t.channels[fold(m.Params[0])]
	if ch == nil {
		return
	}

	modes, symbols := prefixes(is)

	// CHANMODES lists modes in four groups: A and B always take an
	// argument, C takes one only when set, and D never does.
	chanmodes, ok := is.Get("CHANMODES")
	if !ok {
		chanmodes = "beI,k,l,imnpst"
	}
	groups := append(strings.Split(chanmodes, ","), "", "", "")

	args := m.Params[2:]
	next := func() (string, bool) {
		if len(args) == 0 {
			return "", false
		}

		arg := args[0]
		args = args[1:]
		return arg, true
	}

	adding := true
	for _, r := range m.Params[1] {
		switch {
		case r == '+':
			adding = true
		case r == '-':
			adding = false
		case strings.ContainsRune(modes, r):
			arg, ok := next()
			if !ok {
				return
			}

			mem, ok := ch.Members[fold(arg)]
			if !ok {
				continue
			}

			sym := string(symbols[strings.IndexRune(modes, r)])
			if adding {
				if !strings.Contains(mem.Prefixes, sym) {
					mem.Prefixes = sortPrefixes(mem.Prefixes+sym, symbols)
				}
			} else {
				mem.Prefixes = strings.ReplaceAll(mem.Prefixes, sym, "")
			}

			ch.Members[fold(arg)] = mem
		case strings.ContainsRune(groups[0], r), strings.ContainsRune(groups[1], r):
			next()
		case adding && strings.ContainsRune(groups[2], r):
			next()
		}
	}
}

func (t *tracker) channel(fold func(string) string, name string) (Channel, bool) {
	ch, ok := t.channels[fold(name)]
	if !ok {
		return Channel{}, false
	}

	return ch.clone(), true
}

func (t *tracker) snapshot() []Channel {
	ret := make([]Channel, 0, len(t.channels))
	for _, key := range slices.Sorted(maps.Keys(t.channels)) {
		ret = append(ret, t.channels[key].clone())
	}

	return ret
}

// prefixes returns the prefix modes and their symbols from PREFIX, such
// as "ov" and "@+".
func prefixes(is ISupport) (modes, symbols string) {
	v, ok := is.Get("PREFIX")
	if !ok {
		return "ov", "@+"
	}

	modes, symbols, ok = strings.Cut(strings.TrimPrefix(v, "("), ")")
	if !ok || len(modes) != len(symbols) {
		return "", ""
	}

	return modes, symbols
}

// sortPrefixes orders p by rank in symbols, highest first.
func sortPrefixes(p, symbols string) string {
	b := []byte(p)
	slices.SortFunc(b, func(x, y byte) int {
		return strings.IndexByte(symbols, x) - strings.IndexByte(symbols, y)
	})

	return string(b)
}

// foldFunc returns the casefolding function for the server's
// CASEMAPPING, defaulting to rfc1459.
func foldFunc(is ISupport) func(string) string {
	switch is["CASEMAPPING"] {
	case "ascii":
		return foldASCII
	case "rfc1459-strict", "strict-rfc1459":
		return foldStrictRFC1459
	default:
		return foldRFC1459
	}
}

func foldASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func foldRFC1459(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= '^' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func foldStrictRFC1459(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= ']' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
