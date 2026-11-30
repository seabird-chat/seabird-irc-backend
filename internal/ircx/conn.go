package ircx

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"gopkg.in/irc.v4"
)

const (
	// maxServerTagsLen is the most tag data a server may send, including
	// the leading '@' and trailing space.
	maxServerTagsLen = 8191

	// maxClientTagsLen is the most tag data a client may send, including
	// the leading '@' and trailing space.
	maxClientTagsLen = 4094

	// maxLineLen is the longest a line may be, excluding tags but
	// including the trailing CRLF.
	maxLineLen = 512

	writeTimeout = 10 * time.Second
)

var (
	// ErrLineTooLong is wrapped by a ParseError when a line exceeds the
	// maximum length.
	ErrLineTooLong = errors.New("line too long")

	// ErrInvalidMessage is returned when a message can't be written to the
	// wire as-is.
	ErrInvalidMessage = errors.New("invalid message")
)

// ParseError is returned by ReadMessage when a line can't be parsed. It's
// recoverable: the next call to ReadMessage continues with the following
// line.
type ParseError struct {
	Line string
	Err  error
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("parse %q: %v", e.Line, e.Err)
}

func (e *ParseError) Unwrap() error {
	return e.Err
}

// Conn reads and writes IRC messages on a network connection. Reads must
// come from a single goroutine; Write is safe for concurrent use.
type Conn struct {
	nc net.Conn
	r  *bufio.Reader

	mu  sync.Mutex
	buf []byte
}

func NewConn(nc net.Conn) *Conn {
	return &Conn{
		nc: nc,
		r:  bufio.NewReaderSize(nc, maxServerTagsLen+maxLineLen),
	}
}

// ReadMessage returns the next message, skipping empty lines. Malformed
// lines are returned as a *ParseError; any other error comes from the
// underlying connection.
func (c *Conn) ReadMessage() (*irc.Message, error) {
	for {
		line, err := c.readLine()
		if err != nil {
			return nil, err
		}

		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		msg, err := irc.ParseMessage(line)
		if err != nil {
			return nil, &ParseError{Line: line, Err: err}
		}

		return msg, nil
	}
}

func (c *Conn) readLine() (string, error) {
	b, err := c.r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return string(b), err
	}

	// Discard the rest of the line so the next read starts in sync.
	line := string(b)
	for errors.Is(err, bufio.ErrBufferFull) {
		_, err = c.r.ReadSlice('\n')
	}
	if err != nil {
		return "", err
	}

	return "", &ParseError{Line: line, Err: ErrLineTooLong}
}

// Write writes msgs to the connection in a single write, so they can't be
// interleaved with other writes. If any message is invalid, nothing is
// written.
func (c *Conn) Write(msgs ...*irc.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.buf = c.buf[:0]
	for _, m := range msgs {
		line, err := encode(m)
		if err != nil {
			return err
		}

		c.buf = append(c.buf, line...)
		c.buf = append(c.buf, "\r\n"...)
	}

	if err := c.nc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}

	_, err := c.nc.Write(c.buf)
	return err
}

func (c *Conn) Close() error {
	return c.nc.Close()
}

// encode serializes m, returning an error wrapping ErrInvalidMessage if
// the result wouldn't be parsed back into the same message.
func encode(m *irc.Message) (string, error) {
	if m.Command == "" {
		return "", fmt.Errorf("%w: empty command", ErrInvalidMessage)
	}

	for i, p := range m.Params {
		if i == len(m.Params)-1 {
			break
		}

		if p == "" || p[0] == ':' || strings.ContainsRune(p, ' ') {
			return "", fmt.Errorf("%w: param %d (%q) must be last", ErrInvalidMessage, i, p)
		}
	}

	line := m.String()
	if strings.ContainsAny(line, "\r\n\x00") {
		return "", fmt.Errorf("%w: contains CR, LF, or NUL", ErrInvalidMessage)
	}

	rest := line
	if line[0] == '@' {
		tags, after, _ := strings.Cut(line, " ")
		if len(tags)+1 > maxClientTagsLen {
			return "", fmt.Errorf("%w: tags exceed %d bytes", ErrInvalidMessage, maxClientTagsLen)
		}

		rest = after
	}

	if len(rest)+2 > maxLineLen {
		return "", fmt.Errorf("%w: line exceeds %d bytes", ErrInvalidMessage, maxLineLen)
	}

	return line, nil
}
