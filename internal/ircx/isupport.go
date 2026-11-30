package ircx

import (
	"strconv"
	"strings"

	"gopkg.in/irc.v4"
)

// ISupport holds the RPL_ISUPPORT (005) tokens the server advertised,
// mapping each token to its value ("" for tokens without one).
type ISupport map[string]string

// Get returns the value of token and whether it was advertised.
func (s ISupport) Get(token string) (string, bool) {
	v, ok := s[token]
	return v, ok
}

// update applies the tokens from a 005 reply. The first param is our nick
// and the last is the human-readable "are supported" text.
func (s ISupport) update(m *irc.Message) {
	if len(m.Params) < 3 {
		return
	}

	for _, tok := range m.Params[1 : len(m.Params)-1] {
		if name, ok := strings.CutPrefix(tok, "-"); ok {
			delete(s, name)
			continue
		}

		name, value, _ := strings.Cut(tok, "=")
		s[name] = unescapeISupport(value)
	}
}

// unescapeISupport decodes \xHH escapes in a token value.
func unescapeISupport(v string) string {
	if !strings.Contains(v, `\x`) {
		return v
	}

	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+3 < len(v) && v[i+1] == 'x' {
			if n, err := strconv.ParseUint(v[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}

		b.WriteByte(v[i])
	}

	return b.String()
}
