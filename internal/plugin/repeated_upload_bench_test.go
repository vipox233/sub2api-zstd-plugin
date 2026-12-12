package plugin

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk"
)

// Each image occupies a separate turn. Vary the viewport of the text-heavy
// screens, or synthesize gradients with correlated luminance and colour noise.
func repeatedUploadFixture(b *testing.B, kind string, count int) []byte {
	const w, h = 1920, 1080
	var turns []string
	for i := range count {
		var encoded bytes.Buffer
		prefix := imageTestPNG
		if kind == "screens" {
			dx := 17 * i
			img := probeScreenshot(w+dx, h, i%2 == 0).SubImage(image.Rect(dx, 0, w+dx, h))
			if err := png.Encode(&encoded, img); err != nil {
				b.Fatal(err)
			}
		} else {
			prefix = imageTestJPEG
			img := image.NewRGBA(image.Rect(0, 0, w, h))
			rng := rand.NewPCG(8021, uint64(i))
			for y := range h {
				for x := range w {
					r := rng.Uint64()
					v := byte(r & 127)
					p := img.Pix[img.PixOffset(x, y):]
					p[0], p[1], p[2], p[3] = v+byte(r>>8&63)+byte(x*64/w), v+byte(r>>16&63)+byte(y*64/h), v+byte(r>>24&63)+byte((x+y)*64/(w+h)), 255
				}
			}
			if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 93}); err != nil {
				b.Fatal(err)
			}
		}
		url := imageTestDataURL(prefix, encoded.Bytes())
		if i%2 == 0 {
			turns = append(turns, imageTestUser(url, "auto"))
		} else {
			turns = append(turns, fmt.Sprintf(`{"type":"function_call","name":"capture","call_id":"c%d","arguments":"{}"}`, i),
				fmt.Sprintf(`{"type":"function_call_output","call_id":"c%d","output":[{"type":"input_image","image_url":"%s"}]}`, i, url))
		}
	}
	return imageTestTurn(turns...)
}

// Run with -benchtime=1x. Only the local TLS peer receives data. It sends the
// first text event as soon as the full request has crossed a 5 Mbps body link.
func BenchmarkRepeatedUpload5Mbps(b *testing.B) {
	for _, sample := range []struct {
		name  string
		count int
	}{{"screens", 6}, {"jpeg", 11}} {
		b.Run(sample.name, func(b *testing.B) {
			body := repeatedUploadFixture(b, sample.name, sample.count)
			for _, profile := range []struct{ name, config string }{
				{"base", `{"image_enabled":true}`},
				{"history", `{"image_enabled":true,"image_history_mode":"fit540"}`},
				{"fast", `{"image_enabled":true,"image_resize_mode":"fit720","image_tool_resize_mode":"fit720","image_history_mode":"fit540","image_jpeg_quality":68}`},
				{"tiny", `{"image_enabled":true,"image_resize_mode":"fit720","image_tool_resize_mode":"fit720","image_history_mode":"fit360","image_jpeg_quality":60}`},
			} {
				b.Run(profile.name, func(b *testing.B) {
					benchRepeatedUpload(b, body, sample.count, profile.config)
				})
			}
		})
	}
}

func benchRepeatedUpload(b *testing.B, body []byte, count int, config string) {
	const event = `data: {"type":"response.output_text.delta","delta":"好"}` + "\n\n"
	var wire atomic.Int64
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		block := make([]byte, 16<<10)
		start := time.Now()
		var n int64
		for {
			read, err := r.Body.Read(block)
			n += int64(read)
			time.Sleep(time.Until(start.Add(time.Duration(n) * time.Second / 625000)))
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Error(err)
				return
			}
		}
		wire.Add(n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, event)
	}))
	defer origin.Close()
	p := New(sdk.Info{})
	defer p.Close()
	if err := p.ApplyConfig(b.Context(), []byte(config)); err != nil {
		b.Fatal(err)
	}
	localOriginTransport(b, p, origin, "")
	begin := time.Now()
	cold, err := p.prepareBody(b.Context(), io.NopCloser(bytes.NewReader(body)), int64(len(body)), p.state.config, true, true)
	coldTime := time.Since(begin)
	if err != nil {
		b.Fatal(err)
	}
	cold.close()
	if cold.imageReport.Replaced != count {
		b.Fatalf("cold replacements: %d/%d", cold.imageReport.Replaced, count)
	}

	var first time.Duration
	var prepare float64
	b.ResetTimer()
	for range b.N {
		req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, officialURL, bytes.NewReader(body))
		if err != nil {
			b.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		start := time.Now()
		resp, err := p.RoundTrip(req, oauthMeta(body))
		if err != nil {
			b.Fatal(err)
		}
		data := make([]byte, len(event))
		_, err = io.ReadFull(resp.Body, data)
		first += time.Since(start)
		_, drainErr := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil || drainErr != nil || string(data) != event {
			b.Fatalf("missing first text: %v, %v", err, drainErr)
		}
		latest := p.recent.snapshot()[0]
		if latest.CacheHits != count || latest.Replaced != count {
			b.Fatalf("warm hits: %d, replacements: %d", latest.CacheHits, latest.Replaced)
		}
		prepare += latest.PrepareMilliseconds
	}
	b.StopTimer()
	b.ReportMetric(float64(len(body)), "input_B")
	b.ReportMetric(float64(wire.Load())/float64(b.N), "wire_B")
	b.ReportMetric(float64(coldTime)/1e6, "cold_ms")
	b.ReportMetric(prepare/float64(b.N), "prepare_ms")
	b.ReportMetric(float64(first)/1e6/float64(b.N), "first_text_ms")
}
