package ircx

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/irc.v4"
)

// maxCapReqLen bounds the cap list in a single CAP REQ, leaving room for
// the command and any prefix the server adds.
const maxCapReqLen = 400

// CapError is returned by Run when a required cap couldn't be enabled.
type CapError struct {
	Name   string
	Reason string
}

func (e *CapError) Error() string {
	return fmt.Sprintf("cap %s: %s", e.Name, e.Reason)
}

// Caps is a snapshot of capability state. Available maps each cap the
// server advertised to its value ("" for caps without one).
type Caps struct {
	Available map[string]string
	Enabled   map[string]struct{}
}

func (c Caps) IsAvailable(name string) bool {
	_, ok := c.Available[name]
	return ok
}

func (c Caps) IsEnabled(name string) bool {
	_, ok := c.Enabled[name]
	return ok
}

type capReq struct {
	names    []string
	required bool
}

// capState drives CAP negotiation. handle and welcome return the messages
// to send in response; callers hold the client lock.
type capState struct {
	Caps

	// wanted maps each requested cap to whether it's required.
	wanted map[string]bool

	// pending holds outstanding REQs in the order they were sent. Servers
	// answer them in order, so ACK and NAK pop from the front.
	pending []capReq

	// ended is set once negotiation is over, either by sending CAP END or
	// by registration completing without it.
	ended bool

	// hold delays CAP END while SASL is in progress.
	hold bool
}

func newCapState() capState {
	return capState{
		Caps: Caps{
			Available: make(map[string]string),
			Enabled:   make(map[string]struct{}),
		},
		wanted: make(map[string]bool),
	}
}

func (s *capState) want(name string, required bool) {
	s.wanted[name] = s.wanted[name] || required
}

func (s *capState) snapshot() Caps {
	return Caps{
		Available: maps.Clone(s.Available),
		Enabled:   maps.Clone(s.Enabled),
	}
}

func (s *capState) handle(m *irc.Message) ([]*irc.Message, error) {
	if len(m.Params) < 3 {
		return nil, nil
	}

	list := m.Trailing()

	switch strings.ToUpper(m.Params[1]) {
	case "LS":
		maps.Copy(s.Available, parseCapList(list))

		// A "*" before the list means more LS lines follow.
		if len(m.Params) > 3 && m.Params[2] == "*" {
			return nil, nil
		}

		if s.ended {
			return nil, nil
		}

		return s.request()

	case "ACK":
		for _, name := range strings.Fields(list) {
			if name, ok := strings.CutPrefix(name, "-"); ok {
				delete(s.Enabled, name)
			} else {
				s.Enabled[name] = struct{}{}
			}
		}

		s.popPending()
		return s.maybeEnd(), nil

	case "NAK":
		req := s.popPending()

		// The whole line was rejected. Retry each cap on its own to find
		// out which one the server refused.
		if len(req.names) > 1 {
			var out []*irc.Message
			for _, name := range req.names {
				out = append(out, s.send(capReq{names: []string{name}, required: req.required}))
			}
			return out, nil
		}

		if req.required {
			return nil, &CapError{Name: req.names[0], Reason: "rejected"}
		}

		return s.maybeEnd(), nil

	case "NEW":
		added := parseCapList(list)
		maps.Copy(s.Available, added)

		if !s.ended {
			return nil, nil
		}

		// Required only applies during negotiation, so late arrivals are
		// all requested as optional.
		var names []string
		for _, name := range slices.Sorted(maps.Keys(added)) {
			if _, ok := s.wanted[name]; ok && !s.IsEnabled(name) {
				names = append(names, name)
			}
		}

		var out []*irc.Message
		for _, req := range chunkCaps(names, false) {
			out = append(out, s.send(req))
		}
		return out, nil

	case "DEL":
		for _, name := range strings.Fields(list) {
			delete(s.Available, name)
			delete(s.Enabled, name)
		}
	}

	return nil, nil
}

// welcome is called on RPL_WELCOME. If the server never answered CAP LS,
// negotiation never happened, so any required cap is missing.
func (s *capState) welcome() error {
	if s.ended {
		return nil
	}

	s.ended = true

	for _, name := range slices.Sorted(maps.Keys(s.wanted)) {
		if s.wanted[name] && !s.IsEnabled(name) {
			return &CapError{Name: name, Reason: "not offered"}
		}
	}

	return nil
}

// request sends REQs for every wanted cap the server offers, after the
// final LS line. Required caps go on their own lines so a NAK of an
// optional cap can't take one down with it.
func (s *capState) request() ([]*irc.Message, error) {
	var required, optional []string

	for _, name := range slices.Sorted(maps.Keys(s.wanted)) {
		if !s.IsAvailable(name) {
			if s.wanted[name] {
				return nil, &CapError{Name: name, Reason: "not offered"}
			}
			continue
		}

		if s.IsEnabled(name) {
			continue
		}

		if s.wanted[name] {
			required = append(required, name)
		} else {
			optional = append(optional, name)
		}
	}

	reqs := append(chunkCaps(required, true), chunkCaps(optional, false)...)
	if len(reqs) == 0 {
		return s.maybeEnd(), nil
	}

	out := make([]*irc.Message, 0, len(reqs))
	for _, req := range reqs {
		out = append(out, s.send(req))
	}

	return out, nil
}

func (s *capState) send(req capReq) *irc.Message {
	s.pending = append(s.pending, req)
	return &irc.Message{Command: "CAP", Params: []string{"REQ", strings.Join(req.names, " ")}}
}

func (s *capState) popPending() capReq {
	if len(s.pending) == 0 {
		return capReq{}
	}

	req := s.pending[0]
	s.pending = s.pending[1:]
	return req
}

func (s *capState) maybeEnd() []*irc.Message {
	if s.ended || s.hold || len(s.pending) > 0 {
		return nil
	}

	s.ended = true
	return []*irc.Message{{Command: "CAP", Params: []string{"END"}}}
}

// chunkCaps splits names into REQs that each fit in a single line.
func chunkCaps(names []string, required bool) []capReq {
	var reqs []capReq
	var cur []string
	size := 0

	for _, name := range names {
		if len(cur) > 0 && size+1+len(name) > maxCapReqLen {
			reqs = append(reqs, capReq{names: cur, required: required})
			cur, size = nil, 0
		}

		if len(cur) > 0 {
			size++
		}

		cur = append(cur, name)
		size += len(name)
	}

	if len(cur) > 0 {
		reqs = append(reqs, capReq{names: cur, required: required})
	}

	return reqs
}

// parseCapList parses a space-separated list of caps, each optionally
// followed by "=value".
func parseCapList(list string) map[string]string {
	caps := make(map[string]string)
	for _, tok := range strings.Fields(list) {
		name, value, _ := strings.Cut(tok, "=")
		caps[name] = value
	}

	return caps
}
