package plugin

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk"
	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
	"golang.org/x/net/proxy"
)

const uploadIdleTimeout = 2 * time.Minute

var errUploadIdle = errors.New("upload progress timeout")

// Count accepted writes at the socket, below CONNECT, TLS and HTTP/2. A
// multiplexed socket can serve several requests, so this counter is process-wide.
type meteredConn struct {
	net.Conn
	written *atomic.Int64
}

func (c *meteredConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}
func configureTransport(t *http.Transport, proxyURL string, socketWrite *atomic.Int64) {
	// Allocate per Transport. Direct connections and different account proxy
	// routes must not share TLS session tickets.
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	if t.TLSClientConfig.ClientSessionCache == nil {
		t.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(16)
	}
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &meteredConn{Conn: c, written: socketWrite}, nil
	}
	if u, _ := transport.ParseProxyURL(proxyURL); u != nil && (u.Scheme == "socks5" || u.Scheme == "socks5h") {
		configureSOCKS(t, u)
	}
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second, WriteByteTimeout: uploadIdleTimeout}
	t.OnProxyConnectResponse = func(ctx context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
		if a, ok := ctx.Value(attemptContextKey{}).(*transferAttempt); ok {
			a.proxyResult(false, resp.StatusCode == http.StatusOK)
		}
		if resp.StatusCode != http.StatusOK {
			return proxyStatus(resp.StatusCode)
		}
		return nil
	}
}

// x/net uses the same SOCKS protocol as net/http and accepts a context for the
// whole setup, including the proxy's remote dial. Only setup has this deadline.
type socketDial func(context.Context, string, string) (net.Conn, error)

func (d socketDial) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}
func (d socketDial) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

func configureSOCKS(t *http.Transport, u *url.URL) {
	d, err := proxy.FromURL(u, socketDial(t.DialContext))
	socks, ok := d.(proxy.ContextDialer)
	if err != nil || !ok {
		return // Keep the SDK's SOCKS transport if the provider changes.
	}
	t.Proxy = nil // The dialer below establishes the tunnel.
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		conn, err := socks.DialContext(dialCtx, network, address)
		if a, ok := ctx.Value(attemptContextKey{}).(*transferAttempt); ok {
			a.proxyResult(true, err == nil)
		}
		return conn, err
	}
}

type proxyStatus int

func (s proxyStatus) Error() string { return fmt.Sprintf("proxy CONNECT HTTP %d", int(s)) }

type routeKey struct {
	account int64
	proxy   [32]byte
}

func compressionRoute(meta *sdk.RequestMeta, proxy string) routeKey {
	k := routeKey{proxy: sha256.Sum256([]byte(proxy))}
	if meta != nil {
		k.account = meta.AccountID
	}
	return k
}

type routeCooldowns struct {
	mu     sync.Mutex
	routes map[routeKey]time.Time
}

func (c *routeCooldowns) active(k routeKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.routes[k])
}
func (c *routeCooldowns) reject(k routeKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.routes == nil {
		c.routes = make(map[routeKey]time.Time)
	}
	for route, deadline := range c.routes {
		if !now.Before(deadline) {
			delete(c.routes, route)
		}
	}
	c.routes[k] = now.Add(2 * time.Minute)
}

// The SDK supplies a one-shot pipe. A dial failure can close an attempt before
// its first Read. Keep the untouched source for the next attempt, without buffering.
type retainedInput struct {
	mu     sync.Mutex
	used   bool
	source io.ReadCloser
	once   sync.Once
}

func (s *retainedInput) open() (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used || s.source == nil {
		return nil, errors.New("request source already consumed")
	}
	return &inputCursor{s: s}, nil
}
func (s *retainedInput) close() {
	s.once.Do(func() {
		s.mu.Lock()
		source := s.source
		s.source = nil
		s.mu.Unlock()
		_ = source.Close()
	})
}

type inputCursor struct {
	s               *retainedInput
	touched, closed bool
}

func (c *inputCursor) Read(p []byte) (int, error) {
	c.s.mu.Lock()
	if c.closed || c.s.source == nil {
		c.s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	c.touched = true
	c.s.used = true
	source := c.s.source
	c.s.mu.Unlock()
	return source.Read(p)
}
func (c *inputCursor) Close() error {
	c.s.mu.Lock()
	c.closed = true
	used := c.touched
	c.s.mu.Unlock()
	if used {
		c.s.close()
	}
	return nil
}

type delivery struct {
	send     func(*http.Request) (*http.Response, error)
	lease    *bodyLease
	input    *retainedInput
	record   *requestRecord
	attempts *[]*transferAttempt
	proxy    bool
	retried  bool
}

func (d *delivery) forward(req *http.Request) (*http.Response, error) {
	next := req.Body
	open := req.GetBody
	if next == nil || next == http.NoBody {
		open = func() (io.ReadCloser, error) { return http.NoBody, nil }
	} else if open == nil && d.input != nil {
		open = d.input.open
	}
	for {
		if err := req.Context().Err(); err != nil {
			if next != nil {
				_ = next.Close()
			}
			d.record.Phase = "canceled"
			return nil, transport.Sent("CANCELED", "请求上下文已取消或到期")
		}
		length := req.ContentLength
		if next != nil && next != http.NoBody && length == 0 {
			length = -1
		}
		a := newAttempt(length, d.proxy)
		*d.attempts = append(*d.attempts, a)
		d.record.Attempts = len(*d.attempts)
		d.record.PlannedBytes = length
		resp, failure := d.sendOnce(req, next, a)
		if failure == nil {
			d.record.Phase = ""
			if d.retried {
				d.record.Recovered = true
			}
			return resp, nil
		}
		d.record.Phase = failure.phase
		if req.Context().Err() != nil || !failure.retry || d.retried || open == nil {
			return nil, failure.err
		}
		var err error
		next, err = open()
		if err != nil {
			return nil, failure.err
		}
		delay := time.NewTimer(time.Duration(100+rand.IntN(101)) * time.Millisecond)
		select {
		case <-req.Context().Done():
			delay.Stop()
			if next != nil {
				_ = next.Close()
			}
			return nil, transport.NotSent("CANCELED", "建连重试等待期间请求已取消")
		case <-delay.C:
		}
		d.retried = true
		d.record.RetryReason = failure.err.Code
	}
}

func useNativeReplay(r *http.Request) bool {
	switch r.Method {
	case "GET", "HEAD", "OPTIONS", "TRACE":
		return true
	}
	// A client-provided key is passed through verbatim. Its presence makes Go
	// consider POST idempotent, even when the inference endpoint gives no such guarantee.
	for k := range r.Header {
		if strings.EqualFold(k, "Idempotency-Key") || strings.EqualFold(k, "X-Idempotency-Key") {
			return false
		}
	}
	return true
}

func (d *delivery) sendOnce(req *http.Request, body io.ReadCloser, a *transferAttempt) (*http.Response, *deliveryFailure) {
	ctx, cancel := context.WithCancelCause(req.Context())
	ctx = context.WithValue(ctx, attemptContextKey{}, a)
	r := req.WithContext(httptrace.WithClientTrace(ctx, a.trace(cancel, body != nil && body != http.NoBody)))
	r.Body = a.track(d.lease, body)
	r.GetBody = nil
	// Only RoundTrip can reopen the immutable representation. Existing cursors
	// outlive this call when HTTP/2 completes an upload asynchronously.
	var factoryMu sync.Mutex
	active := true
	if req.GetBody != nil && useNativeReplay(req) {
		r.GetBody = func() (io.ReadCloser, error) {
			factoryMu.Lock()
			defer factoryMu.Unlock()
			if !active {
				return nil, errors.New("request transfer finished")
			}
			b, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			return a.track(d.lease, b), nil
		}
	}
	resp, err := d.send(r)
	factoryMu.Lock()
	active = false
	factoryMu.Unlock()
	a.finish(resp)
	if err == nil && resp != nil {
		if resp.Body == nil {
			resp.Body = http.NoBody
		}
		resp.Body = &cancelBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, attempt: a}
		return resp, nil
	}
	if err == nil {
		err = errors.New("missing upstream response")
	}
	if r.Body != nil {
		_ = r.Body.Close()
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	failure := a.failure(ctx, err)
	a.stopWatch()
	cancel(nil)
	return nil, &failure
}

type cancelBody struct {
	io.ReadCloser
	ctx     context.Context
	cancel  context.CancelCauseFunc
	attempt *transferAttempt
}

func (c *cancelBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if err != nil && errors.Is(context.Cause(c.ctx), errUploadIdle) {
		return n, errUploadIdle
	}
	return n, err
}

func (c *cancelBody) Close() error {
	c.attempt.stopWatch()
	c.cancel(nil)
	err := c.ReadCloser.Close()
	if errors.Is(context.Cause(c.ctx), errUploadIdle) {
		return errUploadIdle
	}
	return err
}
