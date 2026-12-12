package gitrepo

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// go-git's SSH transport ignores the operation's context while connecting
// and during the SSH handshake, so a server that accepts the connection and
// then stays silent would block a worker forever. It does route connections
// through a "proxy" dialer chosen by URL scheme, so SSH operations use a
// private scheme whose dialer applies the operation's context to the whole
// connection: dial, handshake and session. HTTP(S) needs none of this; its
// transport honours the context already.

const dialScheme = "agentflow-ctx"

// connectTimeout bounds the TCP connect (a dropped SYN otherwise waits for
// the kernel's ~2 minute timeout).
const connectTimeout = 15 * time.Second

var (
	registerOnce sync.Once
	dialMu       sync.Mutex
	dialCtxs     = map[string]context.Context{}
	dialSeq      atomic.Int64
)

// sshDialOptions registers ctx for the SSH connections of one operation and
// returns the proxy options that route them through ctxDialer. Call release
// when the operation is done.
func sshDialOptions(ctx context.Context) (opts transport.ProxyOptions, release func()) {
	registerOnce.Do(func() {
		proxy.RegisterDialerType(dialScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
			return ctxDialer{key: u.Host}, nil
		})
	})
	key := "op-" + strconv.FormatInt(dialSeq.Add(1), 10)
	dialMu.Lock()
	dialCtxs[key] = ctx
	dialMu.Unlock()
	return transport.ProxyOptions{URL: dialScheme + "://" + key}, func() {
		dialMu.Lock()
		delete(dialCtxs, key)
		dialMu.Unlock()
	}
}

type ctxDialer struct{ key string }

func (d ctxDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d ctxDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialMu.Lock()
	op := dialCtxs[d.key]
	dialMu.Unlock()
	if op == nil {
		op = context.Background()
	}
	dctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	stopDial := context.AfterFunc(op, cancel)
	defer stopDial()

	conn, err := (&net.Dialer{}).DialContext(dctx, network, addr)
	if err != nil {
		if op.Err() != nil {
			return nil, op.Err()
		}
		return nil, err
	}
	// Closing the connection when the operation ends unblocks a stalled
	// handshake or transfer.
	c := &ctxConn{Conn: conn}
	c.stop = context.AfterFunc(op, func() { conn.Close() })
	return c, nil
}

type ctxConn struct {
	net.Conn
	stop func() bool
}

func (c *ctxConn) Close() error {
	c.stop()
	return c.Conn.Close()
}
