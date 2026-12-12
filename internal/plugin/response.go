package plugin

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
	"github.com/klauspost/compress/zstd"
)

type decodedBody struct {
	io.Reader
	closers []func() error
}

func (b *decodedBody) Close() error {
	var err error
	for i := len(b.closers) - 1; i >= 0; i-- {
		err = errors.Join(err, b.closers[i]())
	}
	return err
}

// decodeResponse mirrors the host's native decoding without buffering SSE.
func decodeResponse(resp *http.Response) error {
	if resp.Body == nil {
		return nil
	}
	encoding := strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ","))
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return nil
	}
	body := &decodedBody{Reader: resp.Body, closers: []func() error{resp.Body.Close}}
	encodings := strings.Split(encoding, ",")
	if len(encodings) > 3 {
		_ = body.Close()
		return errors.New("too many response encodings")
	}
	for i := len(encodings) - 1; i >= 0; i-- {
		switch strings.ToLower(strings.TrimSpace(encodings[i])) {
		case "identity":
		case "gzip", "x-gzip":
			r, err := gzip.NewReader(body.Reader)
			if err != nil {
				_ = body.Close()
				return err
			}
			body.Reader = r
			body.closers = append(body.closers, r.Close)
		case "deflate":
			br := bufio.NewReader(body.Reader)
			header, err := br.Peek(2)
			if err != nil {
				_ = body.Close()
				return err
			}
			var r io.ReadCloser
			if header[0]&0x0f == 8 && (uint16(header[0])<<8|uint16(header[1]))%31 == 0 {
				r, err = zlib.NewReader(br)
				if err != nil {
					_ = body.Close()
					return err
				}
			} else {
				r = flate.NewReader(br)
			}
			body.Reader = r
			body.closers = append(body.closers, r.Close)
		case "br":
			body.Reader = brotli.NewReader(body.Reader)
		case "zstd":
			r, err := zstd.NewReader(body.Reader, zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderMaxWindow(8<<20))
			if err != nil {
				_ = body.Close()
				return err
			}
			body.Reader = r
			body.closers = append(body.closers, func() error { r.Close(); return nil })
		default:
			_ = body.Close()
			return errors.New("unsupported response content encoding")
		}
	}
	resp.Body = body
	resp.Header = resp.Header.Clone()
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

// The SDK reads until EOF and then closes. An early Close has a separate
// outcome so that a partial 200 response cannot inflate successful transfers.
type observedResponse struct {
	io.ReadCloser
	ctx          context.Context
	record       *requestRecord
	start        time.Time
	bytes        atomic.Int64
	firstNanos   atomic.Int64
	textNanos    atomic.Int64
	observer     *textObserver
	requestStart time.Time
	once         sync.Once
	done         func()
}

func observeResponse(ctx context.Context, body io.ReadCloser, r *requestRecord, requestStart time.Time, done func()) *observedResponse {
	return &observedResponse{ReadCloser: body, ctx: ctx, record: r, start: time.Now(), requestStart: requestStart, done: done}
}
func (b *observedResponse) finish(outcome string, err error) {
	b.once.Do(func() {
		b.record.ResponseBytes = b.bytes.Load()
		b.record.FirstBodyMilliseconds = durationMilliseconds(time.Duration(b.firstNanos.Load()))
		b.record.FirstTextMilliseconds = durationMilliseconds(time.Duration(b.textNanos.Load()))
		b.record.StreamMilliseconds = durationMilliseconds(time.Since(b.start))
		b.record.Outcome = outcome
		if err != nil {
			b.record.Phase = "response_stream"
			b.record.Reason = safeReason(err)
			b.record.ErrorCode = "STREAM_READ"
			if errors.Is(err, errUploadIdle) {
				b.record.ErrorCode, b.record.Phase = "UPLOAD_IDLE", "upload"
			}
		}
		if outcome == "canceled" {
			b.record.ErrorCode = "CANCELED"
			b.record.Phase = "response_stream"
		}
		b.done()
	})
}
func (b *observedResponse) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.firstNanos.Load() == 0 {
		b.firstNanos.CompareAndSwap(0, max(1, time.Since(b.requestStart).Nanoseconds()))
	}
	if n > 0 && b.observer != nil && b.observer.feed(p[:n]) {
		b.textNanos.Store(max(1, time.Since(b.requestStart).Nanoseconds()))
		b.observer = nil
	}
	b.bytes.Add(int64(n))
	if err == io.EOF {
		b.finish("complete", nil)
	} else if err != nil {
		if errors.Is(err, errUploadIdle) {
			b.finish("failed", err)
			return n, transport.Sent("UPLOAD_IDLE", "upload · "+safeReason(err))
		}
		if b.ctx.Err() != nil {
			b.finish("canceled", b.ctx.Err())
			return n, b.ctx.Err()
		}
		b.finish("failed", err)
		return n, &transport.Error{Code: "STREAM_READ", Message: "response_stream · " + safeReason(err), RequestSent: true, Err: err}
	}
	return n, err
}
func (b *observedResponse) Close() error {
	err := b.ReadCloser.Close()
	if errors.Is(err, errUploadIdle) {
		b.finish("failed", err)
	} else if b.ctx.Err() != nil {
		b.finish("canceled", b.ctx.Err())
	} else {
		b.finish("closed_early", err)
	}
	return err
}
