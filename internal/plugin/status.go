package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk"
	"github.com/klauspost/compress/zstd"
)

const recentRequestCount = 30

type requestRecord struct {
	At                    time.Time       `json:"at"`
	OriginalBytes         int64           `json:"original_bytes"`
	AfterImageBytes       int64           `json:"after_image_bytes"`
	FinalBytes            int64           `json:"final_bytes"`
	WireBytes             int64           `json:"wire_bytes"`
	Attempts              int             `json:"attempts"`
	UpstreamStatus        int             `json:"upstream_status,omitempty"`
	Zstd                  bool            `json:"zstd"`
	ZstdMilliseconds      float64         `json:"zstd_milliseconds"`
	PlannedBytes          int64           `json:"planned_body_bytes"`
	ResponseBytes         int64           `json:"response_bytes"`
	Outcome               string          `json:"outcome"`
	ErrorCode             string          `json:"error_code,omitempty"`
	Phase                 string          `json:"phase,omitempty"`
	Reason                string          `json:"reason,omitempty"`
	RetryReason           string          `json:"retry_reason,omitempty"`
	Recovered             bool            `json:"recovered,omitempty"`
	Fallback              bool            `json:"fallback_415,omitempty"`
	Protocol              string          `json:"protocol,omitempty"`
	QueueMilliseconds     float64         `json:"queue_ms,omitempty"`
	PrepareMilliseconds   float64         `json:"prepare_ms,omitempty"`
	TotalMilliseconds     float64         `json:"total_ms"`
	FirstBodyMilliseconds float64         `json:"first_body_ms,omitempty"`
	FirstTextMilliseconds float64         `json:"first_text_ms,omitempty"`
	StreamMilliseconds    float64         `json:"stream_ms"`
	Transfers             []attemptReport `json:"transfers,omitempty"`
	fullUpload            bool
	imageReport
}

func (r *requestRecord) finishUploads(attempts []*transferAttempt) {
	for i, a := range attempts {
		view, final, complete := a.snapshot()
		r.Transfers = append(r.Transfers, view)
		r.WireBytes += view.ReadBytes
		r.FinalBytes = final
		r.fullUpload = complete
		if i == 0 && r.OriginalBytes < 0 && complete && !r.Zstd {
			r.OriginalBytes, r.AfterImageBytes = final, final
		}
		if view.Status != 0 && (view.Reopens > 0 || view.Connects > 1) {
			r.Recovered = true
		}
	}
}

type summaryCounters struct {
	Finalized      int64 `json:"finalized"`
	Complete2xx    int64 `json:"complete_2xx"`
	HTTPErrors     int64 `json:"http_errors"`
	Failed         int64 `json:"failed"`
	Canceled       int64 `json:"canceled"`
	EarlyClose     int64 `json:"closed_early"`
	Retried        int64 `json:"retried"`
	Recovered      int64 `json:"recovered"`
	CompleteBodies int64 `json:"complete_bodies"`
	Original       int64 `json:"original_bytes"`
	Selected       int64 `json:"selected_bytes"`
	Read           int64 `json:"read_bytes"`
	AllRead        int64 `json:"all_body_read_bytes"`
}

func (s *summaryCounters) add(r requestRecord) {
	s.Finalized++
	switch r.Outcome {
	case "complete":
		if r.UpstreamStatus >= 200 && r.UpstreamStatus < 300 {
			s.Complete2xx++
		} else {
			s.HTTPErrors++
		}
	case "failed":
		s.Failed++
	case "canceled":
		s.Canceled++
	case "closed_early":
		s.EarlyClose++
	}
	retried := r.RetryReason != ""
	for _, a := range r.Transfers {
		retried = retried || a.Reopens > 0 || a.Connects > 1
	}
	if retried {
		s.Retried++
	}
	if r.Recovered && r.Outcome == "complete" && r.UpstreamStatus >= 200 && r.UpstreamStatus < 300 {
		s.Recovered++
	}
	s.AllRead += r.WireBytes
	if r.fullUpload && r.OriginalBytes >= 0 && r.UpstreamStatus > 0 {
		s.CompleteBodies++
		s.Original += r.OriginalBytes
		s.Selected += r.AfterImageBytes
		s.Read += r.WireBytes
	}
}

type requestHistory struct {
	mu      sync.Mutex
	records [recentRequestCount]requestRecord
	next    int
	count   int
	summary summaryCounters
}

func (h *requestHistory) add(record requestRecord) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.summary.add(record)
	h.records[h.next] = record
	h.next = (h.next + 1) % len(h.records)
	h.count = min(h.count+1, len(h.records))
}

func (h *requestHistory) snapshot() []requestRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]requestRecord, h.count)
	for i := range out {
		out[i] = h.records[(h.next+len(h.records)-1-i)%len(h.records)]
	}
	return out
}

func (h *requestHistory) totals() summaryCounters { h.mu.Lock(); defer h.mu.Unlock(); return h.summary }

func (p *Plugin) recordRequest(record requestRecord) {
	if record.Outcome == "failed" {
		p.stats.errors.Add(1)
	}
	if record.Zstd && record.fullUpload && record.UpstreamStatus > 0 {
		p.stats.compressed.Add(1)
		p.stats.original.Add(record.AfterImageBytes)
		p.stats.wire.Add(record.WireBytes)
	}
	p.images.stats.record(record)
	p.recent.add(record)
}

func (p *Plugin) statusJSON() []byte {
	p.mu.Lock()
	c := p.state.config
	p.mu.Unlock()
	original, wire := p.stats.original.Load(), p.stats.wire.Load()
	percent := float64(0)
	if original > 0 {
		percent = 100 * float64(original-wire) / float64(original)
	}
	result := map[string]any{
		"version": p.info.Version, "algorithm": "zstd", "level": c.ZstdLevel, "zstd_window_mib": c.ZstdWindowMiB, "config": c,
		"started_at": p.started.UTC().Format(time.RFC3339), "transfer_totals": p.recent.totals(),
		"request_body_storage": fmt.Sprintf("memory up to %d MiB per copy, then anonymous temporary files", spoolMemoryBytes>>20),
		"size_limit_unlimited": c.MaxBodyBytes == 0,
		"images":               p.images.status(),
		"recent_requests":      p.recent.snapshot(),
		"stats": map[string]any{
			"socket_write_bytes": p.stats.socketWrite.Load(),
			"total_requests":     p.stats.total.Load(), "compressed_requests": p.stats.compressed.Load(),
			"original_bytes": original, "wire_bytes": wire, "saved_bytes": original - wire, "saving_percent": percent,
			"fallbacks": p.stats.fallbacks.Load(), "skipped_small": p.stats.small.Load(),
			"skipped_large": p.stats.large.Load(), "skipped_busy": p.stats.busy.Load(),
			"skipped_encoding": p.stats.encoding.Load(), "skipped_target": p.stats.target.Load(),
			"skipped_disabled": p.stats.disabled.Load(), "skipped_cooldown": p.stats.cooldown.Load(),
			"skipped_no_gain": p.stats.noGain.Load(), "errors": p.stats.errors.Load(),
			"waiting_requests": p.waiting.Load(), "queued_requests": p.stats.waited.Load(),
			"queue_milliseconds": float64(p.stats.waitMicros.Load()) / 1000, "disk_spooled_requests": p.stats.diskRequests.Load(),
			"in_flight": p.inFlight.Load(), "compression_milliseconds": float64(p.stats.compressionMicros.Load()) / 1000,
		},
	}
	out, _ := json.Marshal(result)
	return out
}

// Health reports local counters only, without credentials or network calls.
func (p *Plugin) Health(_ context.Context) sdk.Health {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	return sdk.Health{Healthy: !closed, Message: "Zstd 传输插件已就绪；统计自本进程启动开始累计", StatusJSON: p.statusJSON()}
}

// TestConfig verifies compression locally; it never spends upstream tokens.
func (p *Plugin) TestConfig(ctx context.Context, raw []byte) (*sdk.TestResult, error) {
	c, err := DecodeConfig(raw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	started := time.Now()
	sample := bytes.Repeat([]byte(`{"role":"user","content":"Sub2API compression self test 中文"}`), 128)
	encoder, err := p.encoder(c)
	if err != nil {
		return nil, err
	}
	encoded := encoder.EncodeAll(sample, nil)
	p.putEncoder(encoder, c)
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(c.ZstdWindowMiB)<<20))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	decoded, err := decoder.DecodeAll(encoded, nil)
	ok := err == nil && bytes.Equal(decoded, sample)
	message := fmt.Sprintf("本地 Zstd level %d 自检：%d → %d 字节；逐字节还原一致。未向 OpenAI 发送测试请求。", c.ZstdLevel, len(sample), len(encoded))
	if !ok {
		message = "本地 Zstd 压缩还原校验失败"
	}
	return &sdk.TestResult{Success: ok, Message: message, Latency: time.Since(started), StatusJSON: p.statusJSON()}, nil
}
