package plugin

import (
	"bytes"
	"context"
	"encoding/binary"
)

// Inspect the complete RIFF container, including metadata after the pixels.
// The still-image decoder may stop at the first frame and ignore later chunks.
func stillWebPOrientation(ctx context.Context, raw []byte) (int, string) {
	if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WEBP" ||
		uint64(binary.LittleEndian.Uint32(raw[4:])) != uint64(len(raw)-8) {
		return 0, "invalid_webp"
	}
	orientation := 1
	var seenPixels, seenExif bool
	for pos := 12; pos < len(raw); {
		if ctx.Err() != nil {
			return 0, "timeout"
		}
		if len(raw)-pos < 8 {
			return 0, "invalid_webp"
		}
		kind := string(raw[pos : pos+4])
		n := uint64(binary.LittleEndian.Uint32(raw[pos+4:]))
		padded := n + n%2
		if padded > uint64(len(raw)-pos-8) {
			return 0, "invalid_webp"
		}
		payload := raw[pos+8 : pos+8+int(n)]
		switch kind {
		case "ANIM", "ANMF":
			return 0, "animated_webp"
		case "VP8X":
			if n != 10 || pos != 12 {
				return 0, "invalid_webp"
			}
			if payload[0]&2 != 0 {
				return 0, "animated_webp"
			}
		case "VP8 ", "VP8L":
			if seenPixels {
				return 0, "invalid_webp"
			}
			seenPixels = true
		case "EXIF":
			orientation = exifOrientation(bytes.TrimPrefix(payload, []byte("Exif\x00\x00")))
			if seenExif || orientation == 0 {
				return 0, "invalid_webp"
			}
			seenExif = true
		}
		pos += 8 + int(padded)
	}
	if !seenPixels {
		return 0, "invalid_webp"
	}
	return orientation, ""
}
