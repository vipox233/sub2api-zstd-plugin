package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk"
	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
	"github.com/klauspost/compress/zstd"
)

type runtimeState struct {
	config Config
	pool   *connectionPool
}

type connectionPool struct {
	*transport.Pool
	users   int
	retired bool
}

type counters struct {
	total, compressed, original, wire, fallbacks                     atomic.Int64
	small, large, busy, encoding, target, disabled, cooldown, noGain atomic.Int64
	socketWrite, errors, compressionMicros                           atomic.Int64
	waited, waitMicros, diskRequests                                 atomic.Int64
}

// Plugin implements the official v1 OAuth outbound transport contract.
type Plugin struct {
	info      sdk.Info
	mu        sync.Mutex
	state     *runtimeState
	closed    bool
	started   time.Time
	inFlight  atomic.Int64
	notify    chan struct{}
	waiting   atomic.Int64
	cooldowns routeCooldowns
	stats     counters
	images    *imageOptimizer
	encoders  []*zstd.Encoder
	recent    requestHistory
	// Tests substitute the wire transport, without weakening production routing.
	roundTripOverride func(*http.Request, string) (*http.Response, error)
}

// New constructs a healthy plugin with immediately usable defaults.
func New(info sdk.Info) *Plugin {
	p := &Plugin{info: info, started: time.Now(), notify: make(chan struct{})}
	p.state = newState(DefaultConfig(), &p.stats.socketWrite)
	p.images = newImageOptimizer()
	return p
}

func newState(c Config, socketWrite *atomic.Int64) *runtimeState {
	return &runtimeState{config: c, pool: &connectionPool{Pool: transport.NewPool(transport.PoolOptions{
		MaxTransports: 16, MaxIdleConnsPerHost: 8,
		DialTimeout: 10 * time.Second, TLSHandshakeTimeout: 15 * time.Second,
		ResponseHeaderTimeout: time.Duration(c.ResponseHeaderTimeoutSeconds) * time.Second,
		IdleConnTimeout:       3 * time.Minute,
		Configure:             func(raw string, t *http.Transport) { configureTransport(t, raw, socketWrite) },
	})}}
}

// Called with the plugin mutex held. A new pool never interrupts active streams.
func (pool *connectionPool) retire() {
	pool.retired = true
	if pool.users == 0 {
		pool.Close()
	}
}

// Info identifies this executable to the host.
func (p *Plugin) Info() sdk.Info { return p.info }

// ValidateConfig returns complete normalized configuration without changing state.
func (p *Plugin) ValidateConfig(_ context.Context, raw []byte) ([]byte, error) {
	c, err := DecodeConfig(raw)
	if err != nil {
		return nil, err
	}
	// The previous release uses a strict decoder. Restoring the old size
	// profiles and switching history off must allow a package downgrade.
	if c.ImageHistoryMode == "off" {
		c.ImageHistoryMode = ""
	}
	return json.Marshal(c)
}

// ApplyConfig atomically switches settings; active responses keep their transport.
func (p *Plugin) ApplyConfig(_ context.Context, raw []byte) error {
	c, err := DecodeConfig(raw)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("插件已经停止")
	}
	if p.state.config == c {
		return nil
	}
	old := p.state
	if c.ResponseHeaderTimeoutSeconds == old.config.ResponseHeaderTimeoutSeconds {
		p.state = &runtimeState{config: c, pool: old.pool}
	} else {
		p.state = newState(c, &p.stats.socketWrite)
		old.pool.retire()
	}
	p.images.setWorkerLimit(c.imageWorkerCount())
	if !sameZstdSettings(c, old.config) {
		p.encoders = nil
	}
	close(p.notify)
	p.notify = make(chan struct{})

	return nil
}

func (p *Plugin) acquireState() (*runtimeState, func(), error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, transport.NotSent("STOPPED", "插件已经停止")
	}
	s := p.state
	s.pool.users++
	p.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			p.mu.Lock()
			s.pool.users--
			if s.pool.retired && s.pool.users == 0 {
				s.pool.Close()
			}
			p.mu.Unlock()
		})
	}
	return s, release, nil
}

// Close releases idle resources; in-flight responses can finish normally.
func (p *Plugin) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	close(p.notify)
	p.state.pool.retire()
	p.encoders = nil
}

func sameZstdSettings(a, b Config) bool {
	return a.ZstdLevel == b.ZstdLevel && a.ZstdWindowMiB == b.ZstdWindowMiB
}

func (p *Plugin) encoder(c Config) (*zstd.Encoder, error) {
	p.mu.Lock()
	if n := len(p.encoders); n > 0 && sameZstdSettings(p.state.config, c) {
		e := p.encoders[n-1]
		p.encoders[n-1] = nil
		p.encoders = p.encoders[:n-1]
		p.mu.Unlock()
		return e, nil
	}
	p.mu.Unlock()
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(c.ZstdLevel)),
		zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(c.ZstdWindowMiB<<20), zstd.WithLowerEncoderMem(true),
		zstd.WithAllLitEntropyCompression(true))
}

func (p *Plugin) putEncoder(e *zstd.Encoder, c Config) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed && sameZstdSettings(p.state.config, c) && len(p.encoders) < 4 {
		p.encoders = append(p.encoders, e)
	}
}

// reserve waits without reading or buffering a queued request. A saturated
// compression budget must not silently send a large uncompressed upload.
func (p *Plugin) reserve(ctx context.Context) (func(), error) {
	waited := false
	started := time.Now()
	defer func() {
		if waited {
			p.waiting.Add(-1)
			p.stats.waitMicros.Add(time.Since(started).Microseconds())
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errors.New("plugin stopped")
		}
		if p.inFlight.Load() < p.state.config.MaxInFlight {
			p.inFlight.Add(1)
			p.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					p.mu.Lock()
					p.inFlight.Add(-1)
					if !p.closed {
						close(p.notify)
						p.notify = make(chan struct{})
					}
					p.mu.Unlock()
				})
			}, nil
		}
		changed := p.notify
		p.mu.Unlock()
		if !waited {
			waited = true
			p.waiting.Add(1)
			p.stats.waited.Add(1)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func compressionTarget(req *http.Request, meta *sdk.RequestMeta) bool {
	if meta == nil || meta.Platform != "openai" || meta.AccountType != "oauth" ||
		req == nil || req.URL == nil || req.Method != http.MethodPost {
		return false
	}
	u := req.URL
	if u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "chatgpt.com") ||
		(u.Port() != "" && u.Port() != "443") || u.User != nil || u.Fragment != "" {
		return false
	}
	if req.Host != "" && !strings.EqualFold(req.Host, u.Host) {
		return false
	}
	if u.EscapedPath() != "/backend-api/codex/responses" && u.EscapedPath() != "/backend-api/codex/responses/" {
		return false
	}
	media, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	return err == nil && strings.EqualFold(media, "application/json")
}

// RoundTrip compresses only the final official OAuth Responses JSON request.
func (p *Plugin) RoundTrip(req *http.Request, meta *sdk.RequestMeta) (response *http.Response, resultErr error) {
	p.stats.total.Add(1)
	start := time.Now()
	record := requestRecord{OriginalBytes: -1, AfterImageBytes: -1, PlannedBytes: -1}
	finished := newBodyLease(func() {
		record.At = time.Now().UTC()
		record.TotalMilliseconds = durationMilliseconds(time.Since(start))
		p.recordRequest(record)
	})
	defer finished.done()
	defer func() {
		if resultErr != nil {
			record.ErrorCode = transport.Code(resultErr)
			record.Reason = resultErr.Error()
			record.Outcome = "failed"
			if record.ErrorCode == "CANCELED" {
				record.Outcome = "canceled"
			}
		}
	}()
	if req == nil || req.URL == nil {
		if req != nil && req.Body != nil {
			_ = req.Body.Close()
		}
		record.Phase = "prepare"
		return nil, transport.NotSent("INVALID_REQUEST", "请求或目标地址缺失")
	}
	r := req.Clone(req.Context())
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	handedToTransport := false
	defer func() {
		if !handedToTransport && r.Body != nil {
			_ = r.Body.Close()
		}
	}()
	s, release, err := p.acquireState()
	if err != nil {
		record.Phase = "prepare"
		return nil, err
	}
	defer func() {
		if response == nil {
			release()
		}
	}()
	c := s.config
	proxy := ""
	if c.ProxyMode == "account" && meta != nil {
		proxy = meta.ProxyURL
	}
	var send func(*http.Request) (*http.Response, error)
	if p.roundTripOverride != nil {
		send = func(req *http.Request) (*http.Response, error) { return p.roundTripOverride(req, proxy) }
	} else {
		rt, getErr := s.pool.Get(proxy)
		if getErr != nil {
			record.Phase = "proxy"
			return nil, transport.NotSent(transport.CodeProxyInvalid, "代理地址或协议无效")
		}
		send = rt.RoundTrip
	}
	r.Header.Set("Accept-Encoding", "identity")
	record.OriginalBytes, record.AfterImageBytes = r.ContentLength, r.ContentLength
	var prepared *preparedBody
	var input *retainedInput
	var attempts []*transferAttempt
	uploadsFinished := finished.hold()
	lease := newBodyLease(func() {
		prepared.close()
		if input != nil {
			input.close()
		}
		record.finishUploads(attempts)
		uploadsFinished()
	})
	defer lease.done()
	route := compressionRoute(meta, proxy)
	target := compressionTarget(r, meta)
	encoded := strings.TrimSpace(strings.Join(r.Header.Values("Content-Encoding"), ",")) != ""
	hasBody := r.Body != nil && r.Body != http.NoBody
	if !hasBody {
		record.OriginalBytes, record.AfterImageBytes = 0, 0
	} else if r.ContentLength <= 0 {
		record.OriginalBytes, record.AfterImageBytes = -1, -1
	}
	zstdEligible := false
	imageEligible := c.ImageEnabled && target && !encoded && hasBody
	if imageEligible && bodyExceedsLimit(r.ContentLength, c.ImageMaxBodyBytes) {
		record.skip("request_limit", 1, 0)
		imageEligible = false
	}
	switch {
	case !c.CompressionEnabled:
		p.stats.disabled.Add(1)
	case !target:
		p.stats.target.Add(1)
	case encoded:
		p.stats.encoding.Add(1)
	case p.cooldowns.active(route):
		p.stats.cooldown.Add(1)
	case !hasBody || (r.ContentLength > 0 && r.ContentLength < c.MinBodyBytes):
		p.stats.small.Add(1)
	case !imageEligible && bodyExceedsLimit(r.ContentLength, c.MaxBodyBytes):
		p.stats.large.Add(1)
	default:
		zstdEligible = true
	}

	if imageEligible || zstdEligible {
		// Bounded small bodies may prepare inline. Large or unknown-length
		// bodies share the global read/encode queue, even across config reloads.
		unreserve := func() {}
		if r.ContentLength <= 0 || r.ContentLength > max(64<<10, c.MinBodyBytes) {
			queuedAt := time.Now()
			unreserve, err = p.reserve(r.Context())
			record.QueueMilliseconds = durationMilliseconds(time.Since(queuedAt))
			if err != nil {
				record.Phase = "queue"
				return nil, localFailure(r.Context(), err, "PREPARE_QUEUE")
			}
		}
		if zstdEligible && p.cooldowns.active(route) {
			p.stats.cooldown.Add(1)
			zstdEligible = false
		}
		if imageEligible || zstdEligible {
			src := r.Body
			prepareAt := time.Now()
			prepared, err = p.prepareBody(r.Context(), src, record.OriginalBytes, c, zstdEligible, imageEligible)
			record.PrepareMilliseconds = durationMilliseconds(time.Since(prepareAt))
			unreserve()
			if err != nil {
				r.Body = nil // Preparation has closed the input.
				record.Phase = "prepare"
				return nil, localFailure(r.Context(), err, "COMPRESSION_PREPARE")
			}
			record.ZstdMilliseconds = durationMilliseconds(prepared.zstdTime)
			p.stats.compressionMicros.Add(prepared.zstdTime.Microseconds())
			if prepared.usedDisk {
				p.stats.diskRequests.Add(1)
			}
			if imageEligible {
				record.imageReport = prepared.imageReport
				if bodyExceedsLimit(prepared.raw.size, c.ImageMaxBodyBytes) {
					record.skip("request_limit", 1, 0)
				}
			}
			if prepared.overLimit {
				if zstdEligible {
					p.stats.large.Add(1)
				}
				r.Body = &combinedBody{Reader: io.MultiReader(prepared.raw.reader(), src), closer: src}
				r.GetBody = nil
				r.ContentLength = -1
				r.Header.Del("Content-Length")
				r.Header.Del("Transfer-Encoding")
				r.TransferEncoding = nil
			} else {
				record.OriginalBytes = prepared.raw.size
				record.AfterImageBytes = prepared.selectedSize()
				if prepared.compressed {
					setSpoolBody(r, &prepared.encoded)
					r.Header.Set("Content-Encoding", "zstd")
					record.Zstd = true
				} else {
					setSelectedBody(r, prepared)
					if zstdEligible {
						switch {
						case prepared.selectedSize() < c.MinBodyBytes:
							p.stats.small.Add(1)
						case bodyExceedsLimit(record.AfterImageBytes, c.MaxBodyBytes):
							p.stats.large.Add(1)
						default:
							p.stats.noGain.Add(1)
						}
					}
				}
			}
		} else {
			unreserve()
		}
	}
	if err = r.Context().Err(); err != nil {
		record.Phase = "prepare"
		return nil, localFailure(r.Context(), err, "CANCELED")
	}
	if r.GetBody == nil && r.Body != nil && r.Body != http.NoBody {
		input = &retainedInput{source: r.Body}
		r.Body, _ = input.open()
	}
	handedToTransport = true
	group := delivery{send: send, lease: lease, input: input, record: &record, attempts: &attempts, proxy: proxy != ""}
	resp, err := group.forward(r)
	if err != nil {
		return nil, err
	}
	if record.Zstd && resp.StatusCode == http.StatusUnsupportedMediaType && c.FallbackOn415 {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		attempts[len(attempts)-1].stopUpload()
		p.stats.fallbacks.Add(1)
		record.Fallback = true
		retry := r.Clone(r.Context())
		setSelectedBody(retry, prepared)
		retry.Header.Del("Content-Encoding")
		resp, err = group.forward(retry)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			p.cooldowns.reject(route)
		}
	}
	record.UpstreamStatus = resp.StatusCode
	record.Protocol = resp.Proto
	if err = decodeResponse(resp); err != nil {
		record.Phase = "response_decode"
		return nil, transport.Sent("RESPONSE_ENCODING", "响应解码失败 · "+safeReason(err))
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	streamDone := finished.hold()
	body := observeResponse(r.Context(), resp.Body, &record, start, func() { release(); streamDone() })
	if target && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); typ == "text/event-stream" {
			body.observer = &textObserver{}
		}
	}
	resp.Body = body
	return resp, nil
}

func setSelectedBody(req *http.Request, prepared *preparedBody) {
	if len(prepared.edits) == 0 {
		setSpoolBody(req, &prepared.raw)
		return
	}
	req.Body = io.NopCloser(prepared.selectedReader())
	req.ContentLength = prepared.selectedSize()
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(prepared.selectedReader()), nil }
	req.TransferEncoding = nil
	req.Header.Del("Content-Length")
	req.Header.Del("Transfer-Encoding")
}

func setSpoolBody(req *http.Request, body *spool) {
	req.Body = body.reader()
	req.ContentLength = body.size
	req.GetBody = func() (io.ReadCloser, error) { return body.reader(), nil }
	req.TransferEncoding = nil
	req.Header.Del("Content-Length")
	req.Header.Del("Transfer-Encoding")
	if body.size == 0 {
		req.Body = http.NoBody
	}
}

type combinedBody struct {
	io.Reader
	closer io.Closer
}

func (b *combinedBody) Close() error { return b.closer.Close() }
