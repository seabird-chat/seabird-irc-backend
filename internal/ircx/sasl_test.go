package ircx

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/seabird-chat/seabird-irc-backend/internal/ircx/sasl"
)

func saslServer(t *testing.T, mech sasl.Client, offered string) *fakeServer {
	t.Helper()

	s := newFakeServer(t, Config{
		Nick: "nick", User: "user", Name: "Real Name",
		SASL: mech,
	})

	s.expectRegistration()
	s.send(":srv CAP * LS :" + offered)

	return s
}

func b64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func TestSASL(t *testing.T) {
	tests := []struct {
		name string
		mech sasl.Client
		want string
	}{
		{"plain", sasl.NewPlainClient("", "user", "pass"), "AUTHENTICATE PLAIN"},
		{"external", sasl.NewExternalClient(""), "AUTHENTICATE EXTERNAL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := saslServer(t, tt.mech, "sasl=PLAIN,EXTERNAL")

			s.expect("CAP REQ sasl")
			s.send(":srv CAP nick ACK sasl")
			s.expect(tt.want)
			s.send("AUTHENTICATE +")

			_, ir, _ := tt.mech.Start()
			if len(ir) == 0 {
				s.expect("AUTHENTICATE +")
			} else {
				s.expect("AUTHENTICATE " + b64(string(ir)))
			}

			// CAP END waits for the result.
			s.send(":srv 900 nick nick!user@host user :You are now logged in")
			s.send(":srv 903 nick :SASL authentication successful")
			s.expect("CAP END")
		})
	}
}

func TestSASLErrors(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		s := saslServer(t, sasl.NewPlainClient("", "user", "bad"), "sasl")
		s.expect("CAP REQ sasl")
		s.send(":srv CAP nick ACK sasl")
		s.expect("AUTHENTICATE PLAIN")
		s.send("AUTHENTICATE +")
		s.readLine()
		s.send(":srv 904 nick :SASL authentication failed")

		want := SASLError{Code: "904", Reason: "SASL authentication failed"}
		s.expect("QUIT :" + want.Error())

		var saslErr *SASLError
		if err := s.wait(); !errors.As(err, &saslErr) || *saslErr != want {
			t.Errorf("Run() = %v, want %v", err, &want)
		}
	})

	t.Run("mechanism not offered", func(t *testing.T) {
		s := saslServer(t, sasl.NewPlainClient("", "user", "pass"), "sasl=EXTERNAL")
		s.expect("CAP REQ sasl")
		s.send(":srv CAP nick ACK sasl")

		want := SASLError{Reason: "mechanism PLAIN not offered, only EXTERNAL"}
		s.expect("QUIT :" + want.Error())

		var saslErr *SASLError
		if err := s.wait(); !errors.As(err, &saslErr) || *saslErr != want {
			t.Errorf("Run() = %v, want %v", err, &want)
		}
	})

	t.Run("cap not offered", func(t *testing.T) {
		s := saslServer(t, sasl.NewPlainClient("", "user", "pass"), "")

		want := CapError{Name: "sasl", Reason: "not offered"}
		s.expect("QUIT :" + want.Error())

		var capErr *CapError
		if err := s.wait(); !errors.As(err, &capErr) || *capErr != want {
			t.Errorf("Run() = %v, want %v", err, &want)
		}
	})
}

// echoMech answers each challenge with the challenge itself.
type echoMech struct {
	challenges []string
}

func (m *echoMech) Start() (string, []byte, error) {
	return "ECHO", nil, nil
}

func (m *echoMech) Next(challenge []byte) ([]byte, error) {
	m.challenges = append(m.challenges, string(challenge))
	return challenge, nil
}

func TestSASLChunking(t *testing.T) {
	mech := &echoMech{}
	s := saslServer(t, mech, "sasl")

	s.expect("CAP REQ sasl")
	s.send(":srv CAP nick ACK sasl")
	s.expect("AUTHENTICATE ECHO")
	s.send("AUTHENTICATE +")
	s.expect("AUTHENTICATE +")

	// 300 bytes is exactly one full chunk of base64, so the challenge
	// and the response each end with "+".
	long := strings.Repeat("x", 300)
	encoded := b64(long)
	s.send("AUTHENTICATE "+encoded, "AUTHENTICATE +")
	s.expect("AUTHENTICATE " + encoded)
	s.expect("AUTHENTICATE +")

	s.send(":srv 903 nick :SASL authentication successful")
	s.expect("CAP END")

	if len(mech.challenges) != 1 || mech.challenges[0] != long {
		t.Errorf("challenges = %q, want one of 300 bytes", mech.challenges)
	}
}
