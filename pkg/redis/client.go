// Package redis implements a minimal RESP (REdis Serialization Protocol) client.
//
// The operator only needs one command -- INFO replication -- to learn how many
// replicas are attached to the master, so this package deliberately implements
// just enough of the protocol instead of pulling in a full Redis client library.
package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// ErrUnexpectedReply is returned when the server answers with something this
// minimal client does not understand.
var ErrUnexpectedReply = errors.New("redis: unexpected reply")

// DefaultTimeout is the dial/read/write timeout used when none is given.
const DefaultTimeout = 3 * time.Second

// Client is a single connection to a Redis server.
type Client struct {
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
}

// Dial opens a TCP connection to addr ("host:port").
func Dial(ctx context.Context, addr string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("redis: dial %s: %w", addr, err)
	}

	return &Client{
		conn:    conn,
		reader:  bufio.NewReader(conn),
		timeout: timeout,
	}, nil
}

// Close closes the underlying connection.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Info runs "INFO <section>" and returns the parsed reply.
func (c *Client) Info(section string) (map[string]string, error) {
	reply, err := c.Do("INFO", section)
	if err != nil {
		return nil, err
	}
	return ParseInfo(reply), nil
}

// Do sends a command and returns the payload of a simple string or bulk string
// reply. Array replies are not supported -- this client only talks to INFO.
func (c *Client) Do(args ...string) (string, error) {
	if c.conn == nil {
		return "", errors.New("redis: connection is not open")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&sb, "$%d\r\n%s\r\n", len(arg), arg)
	}

	if err := c.conn.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return "", fmt.Errorf("redis: set write deadline: %w", err)
	}
	if _, err := c.conn.Write([]byte(sb.String())); err != nil {
		return "", fmt.Errorf("redis: write command: %w", err)
	}

	if err := c.conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return "", fmt.Errorf("redis: set read deadline: %w", err)
	}
	return c.readReply()
}

func (c *Client) readReply() (string, error) {
	line, err := c.readLine()
	if err != nil {
		return "", err
	}
	if line == "" {
		return "", fmt.Errorf("%w: empty reply", ErrUnexpectedReply)
	}

	switch line[0] {
	case '+': // simple string
		return line[1:], nil
	case '-': // error
		return "", fmt.Errorf("redis: %s", line[1:])
	case ':': // integer
		return line[1:], nil
	case '$': // bulk string
		size, err := strconv.Atoi(line[1:])
		if err != nil {
			return "", fmt.Errorf("%w: bad bulk length %q", ErrUnexpectedReply, line[1:])
		}
		if size < 0 {
			return "", nil
		}
		// The payload is followed by CRLF.
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(c.reader, buf); err != nil {
			return "", fmt.Errorf("redis: read bulk payload: %w", err)
		}
		return string(buf[:size]), nil
	case '*': // array
		return "", fmt.Errorf("%w: array replies are not supported", ErrUnexpectedReply)
	default:
		return "", fmt.Errorf("%w: %q", ErrUnexpectedReply, line)
	}
}

func (c *Client) readLine() (string, error) {
	line, err := c.reader.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("redis: read line: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// ParseInfo turns the flat text reply of INFO into a map.
//
// The reply looks like
//
//	# Replication
//	role:master
//	connected_slaves:2
//	slave0:ip=10.244.0.7,port=6379,state=online,offset=0,lag=0
//
// Only the first colon of a line separates the key from the value, because the
// per replica lines contain colons themselves.
func ParseInfo(payload string) map[string]string {
	out := make(map[string]string)

	for _, line := range strings.Split(payload, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[key] = value
	}

	return out
}
