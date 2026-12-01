package ircx

import (
	"encoding/base64"
	"fmt"
	"strings"

	"gopkg.in/irc.v4"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx/sasl"
)

// maxSASLChunk is the most base64 sent in one AUTHENTICATE line.
const maxSASLChunk = 400

// SASLError is returned by Run when SASL authentication fails. Code is
// the numeric the server failed it with, or empty if the client gave up.
type SASLError struct {
	Code   string
	Reason string
}

func (e *SASLError) Error() string {
	if e.Code == "" {
		return "sasl: " + e.Reason
	}

	return fmt.Sprintf("sasl: %s (%s)", e.Reason, e.Code)
}

// saslState drives authentication during registration. It's only used
// from the read loop.
type saslState struct {
	// client is nil when SASL isn't configured.
	client sasl.Client

	started   bool
	responded bool
	done      bool

	// ir is the initial response, sent in reply to the first challenge.
	ir []byte

	// challenge collects a challenge split across 400-byte lines.
	challenge strings.Builder
}

// startSASL sends AUTHENTICATE once the sasl cap is enabled, if the
// server offers our mechanism.
func (c *Client) startSASL() ([]*irc.Message, error) {
	s := &c.sasl
	if s.client == nil || s.started {
		return nil, nil
	}

	c.mu.Lock()
	enabled := c.caps.IsEnabled("sasl")
	offered := c.caps.Available["sasl"]
	c.mu.Unlock()

	if !enabled {
		return nil, nil
	}

	mech, ir, err := s.client.Start()
	if err != nil {
		return nil, &SASLError{Reason: err.Error()}
	}

	// The cap value, when there is one, lists the mechanisms on offer.
	if offered != "" && !containsFold(strings.Split(offered, ","), mech) {
		return nil, &SASLError{Reason: fmt.Sprintf("mechanism %s not offered, only %s", mech, offered)}
	}

	s.started = true
	s.ir = ir

	return []*irc.Message{{Command: "AUTHENTICATE", Params: []string{mech}}}, nil
}

// handleAuthenticate answers a challenge from the server.
func (c *Client) handleAuthenticate(m *irc.Message) ([]*irc.Message, error) {
	s := &c.sasl
	if !s.started || s.done || len(m.Params) == 0 {
		return nil, nil
	}

	// A full-length chunk means more of the challenge follows.
	if chunk := m.Params[0]; chunk != "+" {
		s.challenge.WriteString(chunk)
		if len(chunk) == maxSASLChunk {
			return nil, nil
		}
	}

	encoded := s.challenge.String()
	s.challenge.Reset()

	if !s.responded {
		s.responded = true
		return saslResponse(s.ir), nil
	}

	challenge, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, &SASLError{Reason: fmt.Sprintf("bad challenge: %v", err)}
	}

	resp, err := s.client.Next(challenge)
	if err != nil {
		return nil, &SASLError{Reason: err.Error()}
	}

	return saslResponse(resp), nil
}

// handleSASLResult finishes authentication on success, letting
// registration continue, and fails it otherwise.
func (c *Client) handleSASLResult(m *irc.Message) ([]*irc.Message, error) {
	s := &c.sasl
	if !s.started || s.done {
		return nil, nil
	}

	switch m.Command {
	case irc.RPL_SASLSUCCESS, irc.ERR_SASLALREADY:
		s.done = true

		c.mu.Lock()
		defer c.mu.Unlock()

		c.caps.hold = false
		return c.caps.maybeEnd(), nil

	case irc.ERR_NICKLOCKED, irc.ERR_SASLFAIL, irc.ERR_SASLTOOLONG, irc.ERR_SASLABORTED:
		s.done = true
		return nil, &SASLError{Code: m.Command, Reason: m.Trailing()}
	}

	return nil, nil
}

// saslResponse encodes resp as AUTHENTICATE lines. A response that ends
// on a full chunk, including an empty one, is followed by "+".
func saslResponse(resp []byte) []*irc.Message {
	encoded := base64.StdEncoding.EncodeToString(resp)

	var out []*irc.Message
	for {
		n := min(len(encoded), maxSASLChunk)
		chunk := encoded[:n]
		encoded = encoded[n:]

		if chunk == "" {
			chunk = "+"
		}
		out = append(out, &irc.Message{Command: "AUTHENTICATE", Params: []string{chunk}})

		if n < maxSASLChunk {
			return out
		}
	}
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}

	return false
}
