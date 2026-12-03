package plugin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
)

// Drive the actual HTTP/1 read and write loops independently. net.Pipe provides
// backpressure and participates in synctest's virtual clock without OS sockets.
func TestHTTP1EarlyResponseWhileUploadIsActive(t *testing.T) {
	const prefix, tail = "data: ready\n\n", "data: finished\n\n"
	const chunk = 16 << 10
	const chunks = 8
	for _, stall := range []bool{true, false} {
		name := "slow-upload-and-long-stream"
		if stall {
			name = "stalled-upload"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPlugin(t, nil)
				rt, err := p.state.pool.Get("")
				if err != nil {
					t.Fatal(err)
				}
				client, peer := net.Pipe()
				defer client.Close()
				defer peer.Close()
				var dials atomic.Int32
				rt.DialContext = func(context.Context, string, string) (net.Conn, error) {
					if dials.Add(1) != 1 {
						return nil, errors.New("unexpected repeated attempt")
					}
					return client, nil
				}
				// The outer deadline makes the old behavior fail deterministically.
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
				defer cancel()
				wrote := make(chan struct{}, 1)
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					WroteRequest: func(info httptrace.WroteRequestInfo) {
						if info.Err == nil {
							wrote <- struct{}{}
						}
					},
				})
				stopped := make(chan struct{})
				defer close(stopped)
				peerDone := make(chan error, 1)
				go func() {
					r, err := http.ReadRequest(bufio.NewReader(peer))
					if err == nil {
						_, err = fmt.Fprintf(peer, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\n\r\n%s", len(prefix)+len(tail), prefix)
					}
					if err != nil {
						peerDone <- err
						return
					}
					if stall {
						<-stopped // the peer keeps the response open and stops reading the upload.
						return
					}
					for range chunks {
						time.Sleep(30 * time.Second)
						if _, err := io.CopyN(io.Discard, r.Body, chunk); err != nil {
							peerDone <- err
							return
						}
					}
					select {
					case <-wrote:
					case <-ctx.Done():
						peerDone <- ctx.Err()
						return
					}
					time.Sleep(5 * time.Minute)
					_, err = io.WriteString(peer, tail)
					peerDone <- err
				}()

				body := bytes.Repeat([]byte{'x'}, chunks*chunk)
				source := &closeTrackingBody{Reader: bytes.NewReader(body)}
				req := testRequest(t, "http://example.test/upload", body).WithContext(ctx)
				req.Body, req.GetBody = source, nil
				start := time.Now()
				resp, err := p.RoundTrip(req, oauthMeta(body))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				first := make([]byte, len(prefix))
				if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != prefix || source.closed.Load() {
					t.Fatalf("early response: prefix=%q err=%v source closed=%t", first, err, source.closed.Load())
				}
				rest, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				synctest.Wait()
				if !source.closed.Load() || dials.Load() != 1 {
					t.Fatalf("upload source closed=%t, connection attempts=%d", source.closed.Load(), dials.Load())
				}
				elapsed := time.Since(start)
				report := latestHealthRequest(t, p)
				if stall {
					assertMayHaveSent(t, readErr)
					if transport.Code(readErr) != "UPLOAD_IDLE" || report.ErrorCode != "UPLOAD_IDLE" || report.Outcome != "failed" {
						t.Fatalf("early 200 masked upload timeout: read=%v report=%+v", readErr, report)
					}
					// The first interval may observe the last bytes prefetched by the writer.
					if ctx.Err() != nil || elapsed < 2*time.Minute || elapsed > 4*time.Minute+time.Second {
						t.Fatalf("expected upload watchdog before outer deadline: elapsed=%s context=%v", elapsed, ctx.Err())
					}
					return
				}
				if err := <-peerDone; err != nil {
					t.Fatal(err)
				}
				if readErr != nil || string(rest) != tail || elapsed < 9*time.Minute || report.Outcome != "complete" || report.ErrorCode != "" {
					t.Fatalf("progressing upload or subsequent long stream interrupted: tail=%q err=%v elapsed=%s report=%+v", rest, readErr, elapsed, report)
				}
			})
		})
	}
}
