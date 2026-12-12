package plugin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestHistoryImageProfilesPreserveNewestGroup(t *testing.T) {
	cfg, err := DecodeConfig([]byte(`{"image_enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ImageHistoryMode != "off" {
		t.Errorf("old config defaulted to %q", cfg.ImageHistoryMode)
	}
	baseline := imageTestPlugin(t, map[string]any{"image_jpeg_quality": 92})
	off, err := baseline.ValidateConfig(t.Context(), []byte(`{"image_history_mode":"off"}`))
	if err != nil || !json.Valid(off) || bytes.Contains(off, []byte(`"image_history_mode"`)) {
		t.Fatalf("disabled mode must remain readable by older releases: %s, %v", off, err)
	}
	on, err := baseline.ValidateConfig(t.Context(), []byte(`{"image_history_mode":"fit540"}`))
	if err != nil || !bytes.Contains(on, []byte(`"image_history_mode":"fit540"`)) {
		t.Fatalf("enabled mode was lost in normalized settings: %s, %v", on, err)
	}
	if _, err := DecodeConfig([]byte(`{"image_history_mode":"unexpected"}`)); err == nil {
		t.Error("accepted unknown history mode")
	}

	// Use the same source in both profiles within one request to exercise cache isolation.
	const w, h = 1024, 576
	src := imageTestDataURL(imageTestJPEG, imageTestJPEGSource(t, w, h))
	other := imageTestDataURL(imageTestJPEG, imageTestJPEGSource(t, 320, 180))
	turn := func(old, tool, protected, recent, second string) []byte {
		return imageTestTurn(
			imageTestUser(old, "auto"),
			`{"type":"function_call","call_id":"c1","name":"screenshot","arguments":"{}"}`,
			`{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"`+tool+`"}]}`,
			imageTestUser(protected, "original"),
			`{"role":"user","content":[{"type":"input_image","image_url":"`+recent+`"},{"type":"input_image","image_url":"`+second+`"}]}`,
			`{"role":"user","content":[{"type":"input_text","text":"continue"}]}`,
		)
	}
	input := turn(src, src, src, src, other)
	run := func(t *testing.T, p *Plugin, body []byte) []byte {
		t.Helper()
		return imageTestUnpack(t, imageTestSend(t, p, body), "zstd")
	}
	full := imageTestReadJPEG(t, run(t, baseline, imageTestTurn(imageTestUser(src, "auto"))), w, h)
	small := imageTestReadJPEG(t, run(t, baseline, imageTestTurn(imageTestUser(other, "auto"))), 320, 180)
	if !bytes.Equal(run(t, baseline, input), turn(full, full, full, full, small)) {
		t.Fatal("history changed without opt-in")
	}
	for _, tc := range []struct {
		mode          string
		width, height int
	}{
		{"fit540", 960, 540}, {"fit360", 640, 360},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			opts := map[string]any{"image_history_mode": tc.mode, "image_jpeg_quality": 92}
			p := imageTestPlugin(t, opts)
			got := run(t, p, input)
			reduced := imageTestReadJPEG(t, got, tc.width, tc.height)
			if !bytes.Equal(got, turn(reduced, reduced, full, full, small)) {
				t.Fatal("wrong tool or latest group profile, original detail changed, or non-image bytes altered")
			}
			if !bytes.Equal(got, run(t, p, input)) {
				t.Fatal("cached history changed the forwarded request")
			}
			opts["image_jpeg_quality"] = 95
			higher := run(t, imageTestPlugin(t, opts), imageTestTurn(imageTestUser(src, "auto"), imageTestUser(other, "auto")))
			if imageTestReadJPEG(t, higher, tc.width, tc.height) != reduced {
				t.Fatal("history JPEG quality exceeded its cap")
			}
		})
	}
	original := imageTestPlugin(t, map[string]any{
		"image_history_mode": "fit360", "image_jpeg_quality": 92,
		"image_resize_mode": "original", "image_tool_resize_mode": "original",
	})
	if !bytes.Equal(run(t, original, input), turn(full, full, full, full, small)) {
		t.Fatal("history mode superseded an explicit original-size profile")
	}
}

func TestFirstTextTimingWithFragmentedSSE(t *testing.T) {
	const end = "\r\n\r\n"
	const prelude = ": heartbeat" + end +
		`data: {"type":"response.created"}` + end +
		`data: {"type":"response.reasoning_summary_text.delta","delta":"hidden-sentinel"}` + end +
		`data: {"type":"response.function_call_arguments.delta","delta":"tool-sentinel"}` + end +
		`data: {"type":"response.output_text.delta","delta":""}` + end +
		`data: {"type":"response.output_text.delta","delta":"malformed-sentinel"` + end
	const text = "event: response.output_text.delta\r\n" + `data: {"delta":"文-sentinel","type":"response.output_text.delta"}` + end
	for _, tc := range []struct {
		name, mime, payload string
		wantText            bool
	}{
		{"first text", "text/event-stream; charset=utf-8", text, true},
		{"event name only", "text/event-stream", "event: response.output_text.delta\n" + `data: {"delta":"文-sentinel"}` + end, true},
		{"no text", "text/event-stream", "data: {\"type\":\"response.completed\"}\n\n", false},
		{"other media type", "application/json", text, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPlugin(t, nil)
				tail := "data: [DONE]\n\n"
				if tc.wantText {
					tail = text + tail
				}
				wire := prelude + tc.payload + tail
				p.roundTripOverride = func(req *http.Request, _ string) (*http.Response, error) {
					defer req.Body.Close()
					if _, err := io.Copy(io.Discard, req.Body); err != nil {
						return nil, err
					}
					resp := response(http.StatusOK, []byte(wire))
					resp.Header.Set("Content-Type", tc.mime)
					resp.Body = io.NopCloser(iotest.OneByteReader(resp.Body))
					return resp, nil
				}
				body := requestFixture(1)
				resp, err := p.RoundTrip(testRequest(t, officialURL, body), oauthMeta(body))
				if err != nil {
					t.Fatal(err)
				}
				var got bytes.Buffer
				// Heartbeat at 50 ms, first text at 100 ms, next event at 150 ms.
				time.Sleep(50 * time.Millisecond)
				for _, part := range []string{prelude, tc.payload} {
					if _, err := io.CopyN(&got, resp.Body, int64(len(part))); err != nil {
						t.Fatal(err)
					}
					time.Sleep(50 * time.Millisecond)
				}
				if _, err := io.Copy(&got, resp.Body); err != nil {
					t.Fatal(err)
				}
				if err := resp.Body.Close(); err != nil {
					t.Fatal(err)
				}
				if got.String() != wire {
					t.Fatal("observation altered response bytes")
				}
				raw := p.Health(t.Context()).StatusJSON
				if bytes.Contains(raw, []byte("sentinel")) || bytes.Contains(raw, []byte("test-fake-token")) {
					t.Fatal("sensitive data exposed in diagnostics")
				}
				var status struct {
					Recent []struct {
						FirstText *float64 `json:"first_text_ms"`
					} `json:"recent_requests"`
				}
				if err := json.Unmarshal(raw, &status); err != nil || len(status.Recent) != 1 {
					t.Fatalf("unexpected diagnostics: %v", err)
				}
				ms := status.Recent[0].FirstText
				if tc.wantText && ms == nil {
					t.Fatal("missing first text time")
				}
				if ms != nil && (!tc.wantText || *ms != 100) {
					t.Fatalf("first text time = %v ms, expected text = %v", *ms, tc.wantText)
				}
			})
		})
	}
}

func TestFirstTextAfterOversizedEvent(t *testing.T) {
	var observer textObserver
	huge := "event: response.output_text.delta\n" + `data: {"delta":"` + strings.Repeat("x", 65<<10) + `"}` + "\n\n"
	if observer.feed([]byte(huge)) || observer.feed([]byte(`data: {"delta":"no event name"}`+"\n\n")) {
		t.Fatal("oversized event or leaked event name triggered first text")
	}
	if !observer.feed([]byte(`data: {"type":"response.output_text.delta","delta":"ok"}` + "\n\n")) {
		t.Fatal("first text missing after oversized event")
	}
}

// The tiny VP8L chunk comes from a synthetic 32x16 solid grey bitmap. Add
// padded XMP to exercise a profitable conversion without a binary fixture.
func TestStaticWebPAndProtectedInputs(t *testing.T) {
	const vp8l = "VP8L\x11\x00\x00\x00\x2f\x1f\xc0\x03\x00\x07\x50\xbf\xfa\xd5\xaf\xff\x81\x88\xe8\x7f\x00\x00"
	const vp8x = "VP8X\x0a\x00\x00\x00\x04\x00\x00\x00\x1f\x00\x00\x0f\x00\x00"
	const xml = `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"/></x:xmpmeta>`
	meta := "XMP \x00\x30\x00\x00" + xml + strings.Repeat(" ", 12288-len(xml))
	riff := func(chunks string) []byte {
		raw := []byte("RIFF....WEBP" + chunks)
		binary.LittleEndian.PutUint32(raw[4:], uint32(len(raw)-8))
		return raw
	}
	still := riff(vp8x + vp8l + meta)
	flagged := bytes.Clone(still)
	flagged[20] |= 2
	item := func(raw []byte) string {
		return imageTestUser(imageTestDataURL("data:image/webp;base64,", raw), "auto")
	}
	kept := []string{item(riff(vp8l)), item(still[:len(still)-1]), item(flagged)}
	for _, name := range []string{"ANIM", "ANMF"} {
		kept = append(kept, item(riff(vp8x+vp8l+name+"\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00"+meta)))
	}
	input := imageTestTurn(append([]string{item(still)}, kept...)...)
	p := imageTestPlugin(t, nil)
	got := imageTestUnpack(t, imageTestSend(t, p, input), "zstd")
	_, url, _ := imageTestDecodeJPEG(t, got, 32, 16)
	if !bytes.Equal(got, imageTestTurn(append([]string{imageTestUser(url, "auto")}, kept...)...)) {
		t.Fatal("changed animated, truncated, or unprofitable WebP")
	}
}

func TestAreaDownsamplingKeepsThinEdges(t *testing.T) {
	// A one-pixel top and right stroke on transparency. Each output pixel
	// covers 2.5 by 3 source pixels. Center sampling would miss the top stroke.
	src := image.NewNRGBA(image.Rect(0, 0, 5, 6))
	for x := range 5 {
		src.Set(x, 0, color.White)
	}
	for y := range 6 {
		src.Set(4, y, color.White)
	}
	for white, want := range map[bool][4]uint32{
		false: {85, 153, 0, 102},
		true:  {255, 255, 255, 255},
	} {
		dst := scaleImageArea(t.Context(), src, 2, 2, white)
		for i, v := range want {
			r, _, _, a := dst.At(i%2, i/2).RGBA()
			if a != 0xffff || r>>8 != v {
				t.Errorf("white background %v, pixel %d: red=%d alpha=%d, want opaque %d", white, i, r>>8, a>>8, v)
			}
		}
	}
}
