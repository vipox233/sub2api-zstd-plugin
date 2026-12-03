package plugin

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk"
)

// Two simultaneous uploads share a receiver paced to 625,000 payload bytes/s.
// The origin releases the first SSE event only after consuming the entire body.
// Timings include local preparation, HTTP and the simulated bottleneck.
func BenchmarkShared5MbpsUpload(b *testing.B) {
	body := benchmarkTextRequest()
	segment := body[100 : 100+(128<<10)]
	body = bytes.Join([][]byte{[]byte(`{"input":"`), segment, segment, []byte(`"}`)}, nil)
	for _, compress := range []bool{false, true} {
		b.Run(fmt.Sprintf("zstd=%t", compress), func(b *testing.B) {
			const clients = 2
			const bytesPerSecond = 625000
			var mu sync.Mutex
			var nextRead time.Time
			var received atomic.Int64
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				chunk := make([]byte, 16<<10)
				for {
					n, err := r.Body.Read(chunk)
					if n > 0 {
						received.Add(int64(n))
						mu.Lock()
						now := time.Now()
						if nextRead.Before(now) {
							nextRead = now
						}
						nextRead = nextRead.Add(time.Duration(n) * time.Second / bytesPerSecond)
						deadline := nextRead
						mu.Unlock()
						time.Sleep(time.Until(deadline))
					}
					if err == io.EOF {
						break
					}
					if err != nil {
						b.Error(err)
						return
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: first\n\n")
			}))
			b.Cleanup(origin.Close)
			p := New(sdk.Info{})
			b.Cleanup(p.Close)
			if err := p.ApplyConfig(b.Context(), []byte(fmt.Sprintf(`{"compression_enabled":%t}`, compress))); err != nil {
				b.Fatal(err)
			}
			localOriginTransport(b, p, origin, "")
			var firstEventNS atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				var group sync.WaitGroup
				for range clients {
					group.Go(func() {
						started := time.Now()
						req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, officialURL, bytes.NewReader(body))
						if err != nil {
							b.Error(err)
							return
						}
						req.Header.Set("Content-Type", "application/json")
						resp, err := p.RoundTrip(req, oauthMeta(body))
						if err != nil {
							b.Error(err)
							return
						}
						_, err = io.ReadFull(resp.Body, make([]byte, 1))
						firstEventNS.Add(time.Since(started).Nanoseconds())
						_, restErr := io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						if err != nil || restErr != nil {
							b.Errorf("SSE: first byte %v, remainder %v", err, restErr)
						}
					})
				}
				group.Wait()
			}
			b.StopTimer()
			requests := float64(b.N * clients)
			b.ReportMetric(float64(received.Load())/requests, "peer_body_B/req")
			b.ReportMetric(float64(firstEventNS.Load())/1e6/requests, "first_event_ms/req")
		})
	}
}
