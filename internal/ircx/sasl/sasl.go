// Package sasl implements the client side of the SASL mechanisms ircx
// supports. Client matches github.com/emersion/go-sasl's, so its
// mechanisms can be used as well.
package sasl

import "errors"

// ErrUnexpectedServerChallenge is returned when the server sends a
// challenge to a mechanism that doesn't expect one.
var ErrUnexpectedServerChallenge = errors.New("sasl: unexpected server challenge")

// Client is the client side of a SASL mechanism.
type Client interface {
	// Start returns the mechanism name and the initial response, which
	// may be empty.
	Start() (mech string, ir []byte, err error)

	// Next returns the response to a challenge from the server.
	Next(challenge []byte) (response []byte, err error)
}

type plainClient struct {
	identity string
	username string
	password string
}

// NewPlainClient returns a PLAIN client (RFC 4616). identity is usually
// empty, meaning the same as username.
func NewPlainClient(identity, username, password string) Client {
	return &plainClient{identity: identity, username: username, password: password}
}

func (c *plainClient) Start() (string, []byte, error) {
	ir := []byte(c.identity + "\x00" + c.username + "\x00" + c.password)
	return "PLAIN", ir, nil
}

func (c *plainClient) Next([]byte) ([]byte, error) {
	return nil, ErrUnexpectedServerChallenge
}

type externalClient struct {
	identity string
}

// NewExternalClient returns an EXTERNAL client (RFC 4422), which relies
// on credentials from outside SASL, such as a TLS client certificate.
// identity is usually empty, meaning the account those credentials
// belong to.
func NewExternalClient(identity string) Client {
	return &externalClient{identity: identity}
}

func (c *externalClient) Start() (string, []byte, error) {
	return "EXTERNAL", []byte(c.identity), nil
}

func (c *externalClient) Next([]byte) ([]byte, error) {
	return nil, ErrUnexpectedServerChallenge
}
