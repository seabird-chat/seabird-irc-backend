package ircx

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
)

// Dialer connects to IRC servers by URL. Its zero value is ready to use.
type Dialer struct {
	// TLSConfig is used for ircs URLs, such as to present a client
	// certificate. If nil, the default configuration is used.
	TLSConfig *tls.Config
}

// Dial connects to the server at rawURL using a zero Dialer.
func Dial(ctx context.Context, rawURL string) (net.Conn, error) {
	var d Dialer
	return d.Dial(ctx, rawURL)
}

// Dial connects to the server at rawURL. Supported schemes are irc,
// ircs, and ircs+unsafe, which skips certificate verification.
func (d *Dialer) Dial(ctx context.Context, rawURL string) (net.Conn, error) {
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
	case "ircs", "ircs+unsafe":
		if port == "" {
			port = "6697"
		}

		tlsConfig = &tls.Config{}
		if d.TLSConfig != nil {
			tlsConfig = d.TLSConfig.Clone()
		}
		if u.Scheme == "ircs+unsafe" {
			tlsConfig.InsecureSkipVerify = true
		}
	default:
		return nil, fmt.Errorf("unknown irc scheme %q", u.Scheme)
	}

	addr := net.JoinHostPort(u.Hostname(), port)
	if tlsConfig == nil {
		var nd net.Dialer
		return nd.DialContext(ctx, "tcp", addr)
	}

	td := tls.Dialer{Config: tlsConfig}
	return td.DialContext(ctx, "tcp", addr)
}
