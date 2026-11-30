package ircx

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
)

// Dial connects to the server at rawURL. Supported schemes are irc,
// ircs, and ircs+unsafe, which skips certificate verification.
func Dial(ctx context.Context, rawURL string) (net.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}

	port := u.Port()
	var tlsConfig *tls.Config

	switch u.Scheme {
	case "irc":
		if port == "" {
			port = "6667"
		}
	case "ircs":
		if port == "" {
			port = "6697"
		}
		tlsConfig = &tls.Config{}
	case "ircs+unsafe":
		if port == "" {
			port = "6697"
		}
		tlsConfig = &tls.Config{InsecureSkipVerify: true}
	default:
		return nil, fmt.Errorf("unknown irc scheme %q", u.Scheme)
	}

	addr := net.JoinHostPort(u.Hostname(), port)
	if tlsConfig == nil {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}

	d := tls.Dialer{Config: tlsConfig}
	return d.DialContext(ctx, "tcp", addr)
}
