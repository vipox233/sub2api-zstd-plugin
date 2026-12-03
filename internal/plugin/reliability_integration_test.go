package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
	"github.com/klauspost/compress/zstd"
)

// Read the same bounded status document consumed by the management UI.
type healthTransfer struct {
	Phase    string `json:"phase"`
	Evidence string `json:"evidence"`
	Read     int64  `json:"body_read_bytes"`
}
type healthRequest struct {
	ErrorCode     string           `json:"error_code"`
	Outcome       string           `json:"outcome"`
	ResponseBytes int64            `json:"response_bytes"`
	Recovered     bool             `json:"recovered"`
	Transfers     []healthTransfer `json:"transfers"`
}

func latestHealthRequest(t *testing.T, p *Plugin) healthRequest {
	t.Helper()
	var health struct {
		Recent []healthRequest `json:"recent_requests"`
	}
	deadline := time.Now().Add(time.Second)
	for {
		if err := json.Unmarshal(p.Health(t.Context()).StatusJSON, &health); err != nil {
			t.Fatal(err)
		}
		if len(health.Recent) > 0 {
			return health.Recent[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not finalize its diagnostics")
		}
		time.Sleep(time.Millisecond)
	}
}

// Keep the normal SDK transport, TLS validation, routing and Go retry policy.
// Only the dial destination and test certificate authority change.
func localOriginTransport(t testing.TB, p *Plugin, origin *httptest.Server, proxy string) *http.Transport {
	t.Helper()
	rt, err := p.state.pool.Get(proxy)
	if err != nil {
		t.Fatal(err)
	}
	rt.TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	rt.TLSClientConfig.ServerName = "example.com" // DNS name in httptest's test certificate.
	if proxy == "" {
		dial := rt.DialContext
		rt.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, origin.Listener.Addr().String())
		}
	}
	return rt
}

// The proxy accepts real CONNECT requests. An optional first disconnect happens
// after receiving CONNECT but before opening any connection to the origin.
func localTunnel(t *testing.T, origin *httptest.Server, dropFirst bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != "chatgpt.com:443" {
			t.Errorf("unexpected tunnel request %s %s", req.Method, req.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		if attempts.Add(1) == 1 && dropFirst {
			return
		}
		upstream, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(client, upstream)
			_ = client.Close()
			close(done)
		}()
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.Close()
		<-done
	}))
	t.Cleanup(server.Close)
	return server, &attempts
}

// Decode exactly what the TLS peer received; using an independent decoder also
// detects incomplete storage or shared-cursor replays.
func checkOriginPayload(t *testing.T, encoding string, data, want []byte) {
	t.Helper()
	if encoding == "zstd" {
		decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			t.Error(err)
			return
		}
		defer decoder.Close()
		data, err = decoder.DecodeAll(data, nil)
		if err != nil {
			t.Errorf("received an invalid Zstd frame: %v", err)
			return
		}
	}
	if !bytes.Equal(data, want) {
		t.Errorf("peer payload: got %d bytes, want %d matching bytes", len(data), len(want))
	}
}

func TestTemporaryProxyDisconnectRecoversPOST(t *testing.T) {
	for _, encoding := range []string{"zstd", "identity"} {
		t.Run(encoding, func(t *testing.T) {
			body := requestFixture(40)
			var posts atomic.Int32
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				data, err := io.ReadAll(r.Body)
				if err != nil || r.Header.Get("Content-Encoding") != encoding {
					t.Errorf("peer encoding=%q read error=%v", r.Header.Get("Content-Encoding"), err)
				}
				checkOriginPayload(t, encoding, data, body)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(origin.Close)
			proxy, connections := localTunnel(t, origin, true)
			p := testPlugin(t, nil)
			localOriginTransport(t, p, origin, proxy.URL)
			req := testRequest(t, officialURL, body).WithContext(t.Context())
			req.GetBody = nil // the host's gRPC upload is single-pass.
			if encoding == "identity" {
				req.Header.Set("Content-Encoding", encoding)
			}
			source := &closeTrackingBody{Reader: req.Body}
			req.Body = source
			meta := oauthMeta(body)
			meta.ProxyURL = proxy.URL
			resp, err := p.RoundTrip(req, meta)
			if err != nil {
				t.Fatalf("temporary CONNECT failure: %v (CONNECT=%d, origin POST=%d)", err, connections.Load(), posts.Load())
			}
			closeResponse(t, resp, nil)
			if connections.Load() != 2 || posts.Load() != 1 || !source.closed.Load() {
				t.Fatalf("CONNECT=%d, origin POST=%d, source closed=%t", connections.Load(), posts.Load(), source.closed.Load())
			}
			report := latestHealthRequest(t, p)
			if !report.Recovered || len(report.Transfers) != 2 || report.Transfers[0].Evidence != "before_request" ||
				report.Transfers[0].Read != 0 || report.Transfers[1].Evidence != "response_headers" || report.Transfers[1].Read <= 0 {
				t.Fatalf("expected a zero-read failed CONNECT and successful retry in one request report: %+v", report)
			}
		})
	}
}

func TestProxyAuthenticationRejectionIsTerminalAndPrivate(t *testing.T) {
	const detail = "private-proxy-ticket-583921"
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, _ = rw.WriteString("HTTP/1.1 407 " + detail + "\r\nContent-Length: 0\r\n\r\n")
		_ = rw.Flush()
	}))
	t.Cleanup(proxy.Close)
	p := testPlugin(t, nil)
	body := requestFixture(40)
	meta := oauthMeta(body)
	meta.ProxyURL = proxy.URL
	_, err := p.RoundTrip(testRequest(t, officialURL, body).WithContext(t.Context()), meta)
	var failure *transport.Error
	if !errors.As(err, &failure) || failure.RequestSent || !strings.Contains(err.Error(), "407") || strings.Contains(err.Error(), detail) {
		t.Fatalf("invalid proxy authentication error classification or redaction: %v", err)
	}
	if connects.Load() != 1 {
		t.Fatalf("permanent proxy rejection triggered %d CONNECT attempts", connects.Load())
	}
}

// Inject a TCP write failure on an already healthy, reused HTTP/1.1
// connection. A zero-byte write gives net/http its actual nothingWrittenError.
type failNextWriteConn struct {
	net.Conn
	armed  *atomic.Bool
	faults *atomic.Int32
}

func (c *failNextWriteConn) Write(data []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		c.faults.Add(1)
		return 0, syscall.ECONNRESET
	}
	return c.Conn.Write(data)
}

func TestReuseResetBeforeFirstWriteRecoversPreparedPOST(t *testing.T) {
	var posts, faults atomic.Int32
	var armed atomic.Bool
	body := requestFixture(40)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		checkOriginPayload(t, "zstd", data, body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(origin.Close)
	p := testPlugin(t, nil)
	rt := localOriginTransport(t, p, origin, "")
	dial := rt.DialContext
	rt.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &failNextWriteConn{Conn: conn, armed: &armed, faults: &faults}, nil
	}
	for i := range 2 {
		armed.Store(i == 1)
		req := testRequest(t, officialURL, body).WithContext(t.Context())
		req.GetBody = nil
		resp, err := p.RoundTrip(req, oauthMeta(body))
		if err != nil {
			t.Fatalf("POST %d: %v (injected faults=%d origin POST=%d)", i+1, err, faults.Load(), posts.Load())
		}
		closeResponse(t, resp, nil)
	}
	if faults.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("injected faults=%d, origin POST=%d; want 1 and 2", faults.Load(), posts.Load())
	}
}

func TestAcknowledgmentLostAfterPOSTIsNotReplayed(t *testing.T) {
	for _, header := range []string{"", "Idempotency-Key", "X-Idempotency-Key"} {
		t.Run("header="+header, func(t *testing.T) {
			var warm atomic.Bool
			var posts atomic.Int32
			body := requestFixture(40)
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if !warm.Swap(true) {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if header != "" && r.Header.Get(header) != "client-key" {
					t.Error("lost the client's idempotency header")
				}
				posts.Add(1)
				panic(http.ErrAbortHandler) // complete upload; no acknowledgment.
			}))
			t.Cleanup(origin.Close)
			p := testPlugin(t, nil)
			localOriginTransport(t, p, origin, "")
			req := testRequest(t, officialURL, body).WithContext(t.Context())
			resp, err := p.RoundTrip(req, oauthMeta(body))
			closeResponse(t, resp, err)
			req = testRequest(t, officialURL, body).WithContext(t.Context())
			if header != "" {
				req.Header.Set(header, "client-key")
			}
			resp, err = p.RoundTrip(req, oauthMeta(body))
			if resp != nil {
				_ = resp.Body.Close()
			}
			assertMayHaveSent(t, err)
			if hits := posts.Load(); hits != 1 {
				t.Fatalf("origin processed the unacknowledged POST %d times", hits)
			}
		})
	}
}

func assertMayHaveSent(t *testing.T, err error) {
	t.Helper()
	var classified *transport.Error
	if !errors.As(err, &classified) || !classified.RequestSent {
		t.Fatalf("expected a transport error preventing host replay; got %v", err)
	}
}

func TestPartialUploadAndInterruptedStreamKeepSinglePOST(t *testing.T) {
	t.Run("upload", func(t *testing.T) {
		var posts, received atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			n, _ := io.CopyN(io.Discard, r.Body, 1024)
			received.Add(n)
			panic(http.ErrAbortHandler)
		}))
		t.Cleanup(upstream.Close)
		p := testPlugin(t, nil)
		body := bytes.Repeat([]byte("x"), 4<<20)
		resp, err := p.RoundTrip(testRequest(t, upstream.URL, body).WithContext(t.Context()), oauthMeta(body))
		if resp != nil {
			_ = resp.Body.Close()
		}
		assertMayHaveSent(t, err)
		if posts.Load() != 1 || received.Load() != 1024 {
			t.Fatalf("partial upload: POST=%d, peer read=%d", posts.Load(), received.Load())
		}
	})
	t.Run("stream", func(t *testing.T) {
		const prefix = "data: first\n\n"
		var posts atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, prefix)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		t.Cleanup(upstream.Close)
		p := testPlugin(t, nil)
		body := requestFixture(2)
		resp, err := p.RoundTrip(testRequest(t, upstream.URL, body).WithContext(t.Context()), oauthMeta(body))
		if err != nil {
			t.Fatal(err)
		}
		got, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil || string(got) != prefix || posts.Load() != 1 {
			t.Fatalf("POST=%d body=%q read error=%v", posts.Load(), got, readErr)
		}
		report := latestHealthRequest(t, p)
		if report.Outcome != "failed" || report.ErrorCode != "STREAM_READ" || report.ResponseBytes != int64(len(prefix)) {
			t.Fatalf("truncated 200 was reported incorrectly: %+v", report)
		}
	})
}

func TestCanceledVersusTimedOutAfterUpload(t *testing.T) {
	for _, cancelClient := range []bool{true, false} {
		name := "header-timeout"
		if cancelClient {
			name = "client-cancel"
		}
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			received := make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				select {
				case received <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			}))
			t.Cleanup(server.Close)
			p := testPlugin(t, nil)
			rt, err := p.state.pool.Get("")
			if err != nil {
				t.Fatal(err)
			}
			if !cancelClient {
				rt.ResponseHeaderTimeout = 100 * time.Millisecond
			}
			body := requestFixture(10)
			req := testRequest(t, server.URL, body).WithContext(ctx)
			done := make(chan error, 1)
			go func() {
				resp, err := p.RoundTrip(req, oauthMeta(body))
				if resp != nil {
					_ = resp.Body.Close()
				}
				done <- err
			}()
			select {
			case <-received:
			case <-ctx.Done():
				t.Fatal("origin never received the POST")
			}
			if cancelClient {
				cancel()
			}
			select {
			case err := <-done:
				assertMayHaveSent(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("request did not stop")
			}
			if !cancelClient && ctx.Err() != nil {
				t.Fatal("test context expired before the transport's header deadline")
			}
			if hits.Load() != 1 {
				t.Fatalf("origin saw %d POSTs", hits.Load())
			}
			report := latestHealthRequest(t, p)
			if cancelClient && (report.Outcome != "canceled" || report.ErrorCode != "CANCELED") {
				t.Fatalf("client cancellation counted incorrectly: %+v", report)
			}
			if !cancelClient && (report.Outcome != "failed" || len(report.Transfers) != 1 || report.Transfers[0].Phase != "wait_headers") {
				t.Fatalf("response header timeout attributed incorrectly: %+v", report)
			}
		})
	}
}

func Test415CooldownIsolatedAcrossRoutes(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	body := requestFixture(40)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoding := r.Header.Get("Content-Encoding")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		checkOriginPayload(t, encoding, raw, body)
		mu.Lock()
		seen = append(seen, encoding)
		first := len(seen) == 1
		mu.Unlock()
		if first {
			http.Error(w, "unsupported encoding", http.StatusUnsupportedMediaType)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(origin.Close)
	a, _ := localTunnel(t, origin, false)
	b, _ := localTunnel(t, origin, false)
	p := testPlugin(t, nil)
	localOriginTransport(t, p, origin, a.URL)
	localOriginTransport(t, p, origin, b.URL)
	for i, route := range []string{a.URL, a.URL, b.URL} {
		meta := oauthMeta(body)
		meta.ProxyURL = route
		if i == 2 {
			meta.AccountID++
		}
		resp, err := p.RoundTrip(testRequest(t, officialURL, body).WithContext(t.Context()), meta)
		closeResponse(t, resp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"zstd", "", "", "zstd"}; !reflect.DeepEqual(seen, want) {
		t.Fatalf("first route fallback, cooldown, second route: got %q want %q", seen, want)
	}
}

func TestHotReloadKeepsIdleConnectionsAndActiveStream(t *testing.T) {
	var sockets atomic.Int32
	closedSockets := make(chan string, 8)
	finish := make(chan struct{})
	finishStream := sync.OnceFunc(func() { close(finish) })
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Peer", r.RemoteAddr)
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/stream" {
			_, _ = io.WriteString(w, "first")
			w.(http.Flusher).Flush()
			select {
			case <-finish:
				_, _ = io.WriteString(w, "last")
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			sockets.Add(1)
		case http.StateClosed:
			closedSockets <- conn.RemoteAddr().String()
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	defer finishStream()
	p := testPlugin(t, nil)
	body := requestFixture(4)
	send := func(path string) *http.Response {
		t.Helper()
		resp, err := p.RoundTrip(testRequest(t, server.URL+path, body).WithContext(t.Context()), oauthMeta(body))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	active := send("/stream")
	defer active.Body.Close()
	warm := send("/warm")
	closeResponse(t, warm, nil)
	if err := p.ApplyConfig(t.Context(), []byte(`{"zstd_level":7}`)); err != nil {
		t.Fatal(err)
	}
	closeResponse(t, send("/after-reload"), nil)
	if got := sockets.Load(); got != 2 {
		t.Errorf("encoding-only reload opened %d total sockets for one idle connection and one live stream; want 2", got)
	}
	if err := p.ApplyConfig(t.Context(), []byte(`{"zstd_level":7,"response_header_timeout_seconds":601}`)); err != nil {
		t.Fatal(err)
	}
	// Hold one old stream while the new timeout takes effect on a new socket.
	current := send("/new-timeout")
	closeResponse(t, current, nil)
	oldPeers := map[string]bool{active.Header.Get("X-Test-Peer"): true, warm.Header.Get("X-Test-Peer"): true}
	if len(oldPeers) != 2 || oldPeers[current.Header.Get("X-Test-Peer")] {
		t.Fatalf("network configuration inherited an old socket: old=%v new=%s", oldPeers, current.Header.Get("X-Test-Peer"))
	}
	finishStream()
	full, err := io.ReadAll(active.Body)
	if err != nil || string(full) != "firstlast" {
		t.Fatalf("active stream after reload: body=%q err=%v", full, err)
	}
	_ = active.Body.Close()
	timeout := time.After(2 * time.Second)
	for len(oldPeers) > 0 {
		select {
		case peer := <-closedSockets:
			delete(oldPeers, peer)
		case <-timeout:
			t.Fatalf("retired pool kept sockets after its final response closed: %v", oldPeers)
		}
	}
}

// Advance virtual time through the real RoundTrip watchdog. Socket-level reset
// and stream tests above exercise the corresponding standard transport callbacks.
func TestUploadIdleDistinguishesStallFromSlowProgress(t *testing.T) {
	for _, stall := range []bool{true, false} {
		name := "slow-progress"
		if stall {
			name = "stalled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPlugin(t, nil)
				var calls int
				p.roundTripOverride = func(r *http.Request, _ string) (*http.Response, error) {
					calls++
					defer r.Body.Close()
					tr := httptrace.ContextClientTrace(r.Context())
					tr.GetConn("local")
					tr.GotConn(httptrace.GotConnInfo{})
					tr.WroteHeaders()
					if stall {
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(5 * time.Minute):
							return nil, errors.New("watchdog did not stop a stalled upload")
						}
					}
					for range 8 {
						time.Sleep(37 * time.Second)
						if err := r.Context().Err(); err != nil {
							return nil, err
						}
						if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
							return nil, err
						}
					}
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return nil, err
					}
					tr.WroteRequest(httptrace.WroteRequestInfo{})
					time.Sleep(5 * time.Minute) // header wait now has its own policy.
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					return response(http.StatusOK, []byte("ok")), nil
				}
				body := requestFixture(2)
				start := time.Now()
				resp, err := p.RoundTrip(testRequest(t, "http://localhost/upload", body).WithContext(t.Context()), oauthMeta(body))
				if stall {
					assertMayHaveSent(t, err)
					if transport.Code(err) != "UPLOAD_IDLE" || time.Since(start) > 3*time.Minute || calls != 1 {
						t.Fatalf("stalled upload: elapsed=%s calls=%d err=%v", time.Since(start), calls, err)
					}
				} else {
					closeResponse(t, resp, err)
					if calls != 1 {
						t.Fatalf("slow but progressing upload made %d attempts", calls)
					}
				}
			})
		})
	}
}

// Count the bytes read by the peer below HTTP parsing. This independent
// observer includes the HTTP/1 request line and headers, just like TCP Write.
type peerReadListener struct {
	net.Listener
	bytes *atomic.Int64
}

func (l *peerReadListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &peerReadConn{Conn: c, bytes: l.bytes}, nil
}

type peerReadConn struct {
	net.Conn
	bytes *atomic.Int64
}

func (c *peerReadConn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	c.bytes.Add(int64(n))
	return n, err
}

func TestSocketWriteCounterMatchesPlaintextPeer(t *testing.T) {
	var bodyRead, socketRead atomic.Int64
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Error(err)
		}
		bodyRead.Add(n)
		w.WriteHeader(http.StatusNoContent)
	}))
	origin.Listener = &peerReadListener{Listener: origin.Listener, bytes: &socketRead}
	origin.Start()
	t.Cleanup(origin.Close)
	p := testPlugin(t, nil)
	body := requestFixture(40)
	for i := range 2 {
		if i == 1 {
			if err := p.ApplyConfig(t.Context(), []byte(`{"response_header_timeout_seconds":601}`)); err != nil {
				t.Fatal(err)
			}
		}
		resp, err := p.RoundTrip(testRequest(t, origin.URL, body).WithContext(t.Context()), oauthMeta(body))
		closeResponse(t, resp, err)
	}
	var health struct {
		Stats struct {
			Written int64 `json:"socket_write_bytes"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(p.Health(t.Context()).StatusJSON, &health); err != nil {
		t.Fatal(err)
	}
	if bodyRead.Load() != 2*int64(len(body)) || health.Stats.Written != socketRead.Load() || socketRead.Load() <= bodyRead.Load() {
		t.Fatalf("plugin TCP Write=%d, peer TCP Read=%d, peer HTTP payload=%d", health.Stats.Written, socketRead.Load(), bodyRead.Load())
	}
	t.Logf("plugin TCP Write=%d, peer TCP Read=%d, peer HTTP payload=%d", health.Stats.Written, socketRead.Load(), bodyRead.Load())
}
