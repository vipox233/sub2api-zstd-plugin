package plugin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
)

type attemptContextKey struct{}

type attemptReport struct {
	Connects     int     `json:"connections"`
	Reused       bool    `json:"reused"`
	DNS          float64 `json:"dns_ms,omitempty"`
	TCP          float64 `json:"tcp_ms,omitempty"`
	TLSResumed   bool    `json:"tls_resumed,omitempty"`
	TLS          float64 `json:"tls_ms,omitempty"`
	ProxyConnect float64 `json:"proxy_connect_ms,omitempty"`
	Acquire      float64 `json:"acquire_ms,omitempty"`
	Upload       float64 `json:"upload_ms,omitempty"`
	Wait         float64 `json:"wait_ms,omitempty"`
	Headers      float64 `json:"roundtrip_ms"`
	ReadBytes    int64   `json:"body_read_bytes"`
	Reopens      int     `json:"body_reopens,omitempty"`
	Evidence     string  `json:"evidence"`
	Error        string  `json:"error,omitempty"`
	Cause        string  `json:"cause,omitempty"`
	Phase        string  `json:"phase,omitempty"`
	Status       int     `json:"status,omitempty"`
}
type transferAttempt struct {
	mu                                                             sync.Mutex
	view                                                           attemptReport
	start, dns, tcp, tlsStart, connected, written, first           time.Time
	proxyReady                                                     time.Time
	socks                                                          bool
	requested, headers, proxy, hasTCP, hasTLS, connectOK, finished bool
	planned                                                        int64
	samples                                                        []*uploadSample
	cursors                                                        []io.Closer
	timer                                                          *time.Timer
}

func newAttempt(planned int64, proxy bool) *transferAttempt {
	return &transferAttempt{start: time.Now(), planned: planned, proxy: proxy}
}
func (a *transferAttempt) track(l *bodyLease, b io.ReadCloser) io.ReadCloser {
	sample := new(uploadSample)
	cursor := l.track(b, sample)
	a.mu.Lock()
	if cursor != nil {
		a.cursors = append(a.cursors, cursor)
	}
	a.samples = append(a.samples, sample)
	a.mu.Unlock()
	return cursor
}
func (a *transferAttempt) stopUpload() {
	a.mu.Lock()
	cursors := a.cursors
	a.cursors = nil
	a.mu.Unlock()
	for _, cursor := range cursors {
		_ = cursor.Close()
	}
}
func (a *transferAttempt) proxyResult(socks, connected bool) {
	a.mu.Lock()
	if !a.proxyReady.IsZero() {
		a.view.ProxyConnect = durationMilliseconds(time.Since(a.proxyReady))
	}
	a.socks, a.connectOK = socks, connected
	a.mu.Unlock()
}
func (a *transferAttempt) trace(cancel context.CancelCauseFunc, watch bool) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn:  func(string) { a.mu.Lock(); a.requested = true; a.mu.Unlock() },
		DNSStart: func(httptrace.DNSStartInfo) { a.mu.Lock(); a.dns = time.Now(); a.mu.Unlock() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			a.mu.Lock()
			if !a.dns.IsZero() {
				a.view.DNS += durationMilliseconds(time.Since(a.dns))
			}
			a.mu.Unlock()
		},
		ConnectStart: func(string, string) {
			a.mu.Lock()
			if a.tcp.IsZero() {
				a.tcp = time.Now()
			}
			a.mu.Unlock()
		},
		ConnectDone: func(_, _ string, err error) {
			a.mu.Lock()
			if !a.tcp.IsZero() && !a.hasTCP {
				a.view.TCP = durationMilliseconds(time.Since(a.tcp))
			}
			if a.proxy && err == nil && a.proxyReady.IsZero() {
				a.proxyReady = time.Now()
			}
			a.hasTCP = a.hasTCP || err == nil
			a.mu.Unlock()
		},
		TLSHandshakeStart: func() { a.mu.Lock(); a.tlsStart = time.Now(); a.mu.Unlock() },
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			a.mu.Lock()
			if !a.tlsStart.IsZero() {
				a.view.TLS += durationMilliseconds(time.Since(a.tlsStart))
			}
			if a.proxy && !a.connectOK && err == nil {
				a.proxyReady = time.Now()
			}
			a.view.TLSResumed = err == nil && cs.DidResume
			a.hasTLS = a.hasTLS || err == nil
			a.mu.Unlock()
		},
		GotConn: func(i httptrace.GotConnInfo) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.finished {
				return
			}
			a.connected = time.Now()
			a.written = time.Time{}
			a.view.Connects++
			a.view.Reused = i.Reused
			a.view.Acquire = durationMilliseconds(a.connected.Sub(a.start))
			if watch {
				a.armIdle(cancel)
			}
		},
		WroteHeaders: func() { a.mu.Lock(); a.headers = true; a.mu.Unlock() },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.disarm()
			if info.Err == nil {
				a.written = time.Now()
				if !a.connected.IsZero() {
					a.view.Upload = durationMilliseconds(a.written.Sub(a.connected))
				}
			}
		},
		GotFirstResponseByte: func() {
			a.mu.Lock()
			if a.first.IsZero() {
				a.first = time.Now()
			}
			a.mu.Unlock()
		},
	}
}

// Timers sample body progress only while a request is writing. Slow transfers
// that keep moving and long-lived response streams have no total time limit.
func (a *transferAttempt) armIdle(cancel context.CancelCauseFunc) {
	a.disarm()
	var last int64
	for _, s := range a.samples {
		last += s.bytes.Load()
	}
	var timer *time.Timer
	timer = time.AfterFunc(uploadIdleTimeout, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.timer != timer {
			return
		}
		var read int64
		for _, s := range a.samples {
			read += s.bytes.Load()
		}
		if last == read {
			a.view.Error, a.view.Cause, a.view.Phase = "UPLOAD_IDLE", safeReason(errUploadIdle), "upload"
			cancel(errUploadIdle)
			return
		}
		last = read
		timer.Reset(uploadIdleTimeout)
	})
	a.timer = timer
}
func (a *transferAttempt) disarm() {
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}
func (a *transferAttempt) stopWatch() {
	a.mu.Lock()
	a.disarm()
	a.mu.Unlock()
}
func (a *transferAttempt) finish(resp *http.Response) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.finished = true
	// A peer can return response headers while the request is still writing.
	// WroteRequest or closing the response ends that asynchronous upload watch.
	if resp == nil {
		a.disarm()
	}
	a.view.Headers = durationMilliseconds(now.Sub(a.start))
	if !a.written.IsZero() {
		end := a.first
		if end.Before(a.written) {
			end = now
		}
		if end.After(a.written) {
			a.view.Wait = durationMilliseconds(end.Sub(a.written))
		}
	} else if !a.connected.IsZero() {
		a.view.Upload = durationMilliseconds(now.Sub(a.connected))
	}
	a.view.Evidence = "unknown"
	if !a.written.IsZero() {
		a.view.Evidence = "written_locally"
	}
	if resp != nil {
		a.view.Status = resp.StatusCode
		a.view.Evidence = "response_headers"
	}
}
func (a *transferAttempt) snapshot() (attemptReport, int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.view
	out.Reopens = max(0, len(a.samples)-1)
	var last int64
	complete := a.planned == 0
	for _, s := range a.samples {
		last = s.bytes.Load()
		out.ReadBytes += last
		complete = (a.planned < 0 && s.eof.Load()) || (a.planned >= 0 && last == a.planned)
	}
	return out, last, complete
}

type deliveryFailure struct {
	phase string
	retry bool
	err   *transport.Error
}

func (a *transferAttempt) failure(ctx context.Context, err error) deliveryFailure {
	a.mu.Lock()
	defer a.mu.Unlock()
	var read int64
	var readErr error
	for _, s := range a.samples {
		read += s.bytes.Load()
		if f := s.failure.Load(); f != nil {
			readErr = f.err
		}
	}
	// Acquisition includes proxy negotiation and TLS. Any earlier GotConn in
	// this RoundTrip (including Go's own retries) makes outer replay ambiguous.
	before := a.requested && a.view.Connects == 0 && !a.headers && a.written.IsZero() && a.first.IsZero() && read == 0
	if before {
		a.view.Evidence = "before_request"
	}
	phase, code := "transport", "TRANSPORT_FAILURE"
	var dns *net.DNSError
	var status proxyStatus
	reason := safeReason(err)
	switch {
	case errors.Is(context.Cause(ctx), errUploadIdle):
		code, phase, reason = "UPLOAD_IDLE", "upload", "上传进度停滞"
	case ctx.Err() != nil:
		code, phase, reason = "CANCELED", "canceled", safeReason(ctx.Err())
	case readErr != nil:
		code, phase, reason = "BODY_READ", "upload", safeReason(readErr)
	case before && errors.As(err, &dns):
		code, phase = "DNS_FAILURE", "dns"
	case before && a.socks && a.hasTCP && !a.connectOK:
		code, phase = "SOCKS_CONNECT", "socks5"
	case before && (errors.As(err, &status) || (a.proxy && a.hasTCP && !a.connectOK && (a.tlsStart.IsZero() || a.hasTLS))):
		code, phase = "PROXY_CONNECT", "proxy_connect"
	case before && !a.tlsStart.IsZero():
		code, phase = "TLS_HANDSHAKE", "tls"
	case before && a.proxy:
		code, phase = "PROXY_DIAL", "proxy_dial"
	case before:
		code, phase = "TCP_DIAL", "connect"
	case strings.Contains(strings.ToLower(err.Error()), "http2") || strings.Contains(strings.ToLower(err.Error()), "stream error"):
		code, phase = "HTTP2_ERROR", "http2"
	case !a.written.IsZero():
		code, phase = "RESPONSE_HEADERS", "wait_headers"
	case a.view.Connects > 0 || read > 0 || a.headers:
		code, phase = "UPLOAD_ERROR", "upload"
	}
	a.view.Error = code
	a.view.Cause = reason
	a.view.Phase = phase
	retry := before && ctx.Err() == nil && transientConnect(err)
	return deliveryFailure{phase, retry, &transport.Error{Code: code, Message: fmt.Sprintf("%s · %s", phase, reason), RequestSent: !before, Err: err}}
}

func transientConnect(err error) bool {
	var status proxyStatus
	if errors.As(err, &status) {
		return status == 408 || status == 502 || status == 503 || status == 504
	}
	if _, retry, ok := socksReply(err); ok {
		return retry
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return !dns.IsNotFound && (dns.IsTemporary || dns.IsTimeout)
	}
	var ne net.Error
	return (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH)
}

// x/net returns RFC 1928 reply codes as fixed strings in a net.OpError.
// Match the complete inner error to avoid interpreting addresses or credentials.
func socksReply(err error) (string, bool, bool) {
	var op *net.OpError
	for errors.As(err, &op) {
		err = op.Err
		if op.Op != "socks connect" || err == nil {
			continue
		}
		reason := strings.TrimPrefix(err.Error(), "unknown error ")
		switch reason {
		case "general SOCKS server failure", "network unreachable", "host unreachable", "connection refused", "TTL expired":
			return reason, true, true
		case "connection not allowed by ruleset", "command not supported", "address type not supported", "no acceptable authentication methods", "username/password authentication failed", "invalid username/password":
			return reason, false, true
		}
	}
	return "", false, false
}

// Only recognized causes may cross the SDK boundary. Addresses, paths, URLs,
// response text, host-provided body errors and arbitrary proxy reasons stay private.
func safeReason(err error) string {
	var status proxyStatus
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var ca x509.UnknownAuthorityError
	var errno syscall.Errno
	var ne net.Error
	if reason, _, ok := socksReply(err); ok {
		return reason
	}
	switch {
	case errors.Is(err, errUploadIdle):
		return "上传进度停滞"
	case errors.Is(err, context.Canceled):
		return "context canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context deadline exceeded"
	case errors.As(err, &status):
		return status.Error()
	case errors.As(err, &cert), errors.As(err, &ca):
		return "TLS certificate verification failed"
	case errors.As(err, &dns):
		if dns.IsNotFound {
			return "no such host"
		}
		if dns.IsTimeout {
			return "DNS lookup timeout"
		}
		return "DNS lookup failed"
	case errors.As(err, &errno):
		return errno.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected EOF"
	case errors.Is(err, io.EOF):
		return "EOF"
	case errors.As(err, &ne) && ne.Timeout():
		return "network timeout"
	}
	msg := strings.ToLower(err.Error())
	for _, known := range []string{"broken pipe", "connection reset", "connection refused", "tls handshake timeout", "authentication failed", "proxy authentication required", "refused_stream", "internal_error", "goaway", "flow_control_error", "protocol_error", "client connection lost", "body exceeds declared content length", "body shorter than declared content length", "no progress", "invalid header", "unsupported response content encoding", "missing upstream response"} {
		if strings.Contains(msg, known) {
			return known
		}
	}
	return "未识别的传输错误"
}
func localFailure(ctx context.Context, err error, code string) error {
	if ctx.Err() != nil {
		return transport.NotSent("CANCELED", safeReason(ctx.Err()))
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		code = "TEMP_STORAGE"
	}
	return &transport.Error{Code: code, Message: "本地准备 · " + safeReason(err), Err: err}
}
