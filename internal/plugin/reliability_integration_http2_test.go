package plugin

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// REFUSED_STREAM explicitly declines processing. INTERNAL_ERROR and
// PROTOCOL_ERROR can follow acceptance and must retain one upstream receipt.
func TestHTTP2ResetSemanticsForPreparedPOST(t *testing.T) {
	for _, code := range []http2.ErrCode{http2.ErrCodeRefusedStream, http2.ErrCodeInternal, http2.ErrCodeProtocol} {
		t.Run(code.String(), func(t *testing.T) {
			body := requestFixture(40)
			var uploads atomic.Int32
			peer := httptest.NewUnstartedServer(nil)
			peer.EnableHTTP2 = true
			peer.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
				"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					preface := make([]byte, len(http2.ClientPreface))
					if _, err := io.ReadFull(conn, preface); err != nil || string(preface) != http2.ClientPreface {
						t.Errorf("HTTP/2 preface: %q, err=%v", preface, err)
						return
					}
					fr := http2.NewFramer(conn, conn)
					if err := fr.WriteSettings(); err != nil {
						t.Error(err)
						return
					}
					var data bytes.Buffer
					for {
						f, err := fr.ReadFrame()
						if err != nil {
							return // the plugin closes idle connections at test cleanup.
						}
						switch f := f.(type) {
						case *http2.SettingsFrame:
							if !f.IsAck() {
								err = fr.WriteSettingsAck()
							}
						case *http2.DataFrame:
							data.Write(f.Data())
							if !f.StreamEnded() {
								continue
							}
							checkOriginPayload(t, "zstd", data.Bytes(), body)
							data.Reset()
							if uploads.Add(1) == 1 {
								err = fr.WriteRSTStream(f.StreamID, code)
							} else {
								var header bytes.Buffer
								_ = hpack.NewEncoder(&header).WriteField(hpack.HeaderField{Name: ":status", Value: "204"})
								err = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: f.StreamID, BlockFragment: header.Bytes(), EndHeaders: true, EndStream: true})
							}
						}
						if err != nil {
							t.Error(err)
							return
						}
					}
				},
			}
			peer.StartTLS()
			t.Cleanup(peer.Close)
			p := testPlugin(t, nil)
			localOriginTransport(t, p, peer, "")
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			req := testRequest(t, officialURL, body).WithContext(ctx)
			req.GetBody = nil
			resp, err := p.RoundTrip(req, oauthMeta(body))
			if code == http2.ErrCodeRefusedStream {
				closeResponse(t, resp, err)
				if resp.ProtoMajor != 2 || uploads.Load() != 2 {
					t.Fatalf("refused stream: protocol=%s peer uploads=%d", resp.Proto, uploads.Load())
				}
				return
			}
			if resp != nil {
				_ = resp.Body.Close()
			}
			assertMayHaveSent(t, err)
			if uploads.Load() != 1 {
				t.Fatalf("ambiguous reset replayed: peer uploads=%d", uploads.Load())
			}
		})
	}
}
