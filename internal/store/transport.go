package store

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// standstill is how long a connection may stand still, or twice that once it
// has sent a lot. One that isn't in use goes before that, after 90 s. Tests
// lower it.
var standstill = 2 * time.Minute

var transport = newTransport()

// newTransport returns what carries requests to a sesh server. They may take
// as long as they need: an archive can be large, and the connection slow.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	limitStandstill(t)
	return t
}

// limitStandstill has t close a connection on which nothing moves, as when
// the network it was made in is gone. The system takes a quarter of an hour
// to notice, in which a save would hold up all others.
func limitStandstill(t *http.Transport) {
	limit, dial := standstill, t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		c := &moving{Conn: conn, limit: limit}
		c.timer = time.AfterFunc(limit, func() {
			c.stood.Store(true)
			conn.Close()
		})
		return c, nil
	}
}

// moving is a connection that its timer closes when nothing moves on it.
type moving struct {
	net.Conn
	limit time.Duration
	timer *time.Timer
	stood atomic.Bool  // it did
	sent  atomic.Int64 // bytes
}

func (c *moving) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, c.moved(err)
}

// Write gets a large body in small parts, from net/http as from crypto/tls.
func (c *moving) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.sent.Add(int64(n))
	return n, c.moved(err)
}

func (c *moving) moved(err error) error {
	if err != nil && c.stood.Load() {
		return fmt.Errorf("the connection stood still: %w", os.ErrDeadlineExceeded)
	}
	limit := c.limit
	if c.sent.Load() > 1<<20 {
		// The system, and a proxy on this computer, take in megabytes at once,
		// and can need minutes to pass them on.
		limit *= 2
	}
	c.timer.Reset(limit)
	return err
}
