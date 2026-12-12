package plugin

import (
	"bytes"
	"encoding/json"
)

// Observe the same bytes the SDK consumes. Never read ahead, stall a partial
// event, or retain a payload in request history. Skip oversized SSE events.
const maxObservedEvent = 64 << 10

type textObserver struct {
	line, data                    []byte
	skip, haveLine, cr, namedText bool
}

func (o *textObserver) feed(chunk []byte) bool {
	for len(chunk) > 0 {
		if o.cr {
			o.cr = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		n := bytes.IndexAny(chunk, "\r\n")
		end := n >= 0
		if !end {
			n = len(chunk)
		}
		o.haveLine = o.haveLine || n > 0
		if n > maxObservedEvent-len(o.line)-len(o.data) {
			o.skip = true
		}
		if !o.skip {
			o.line = append(o.line, chunk[:n]...)
		}
		if !end {
			break
		}
		o.cr, chunk = chunk[n] == '\r', chunk[n+1:]
		if !o.haveLine {
			if !o.skip && isTextDelta(o.data, o.namedText) {
				return true
			}
			o.data, o.skip, o.namedText = o.data[:0], false, false
		} else if !o.skip && bytes.HasPrefix(o.line, []byte("event:")) {
			o.namedText = bytes.Equal(bytes.TrimSpace(o.line[6:]), []byte("response.output_text.delta"))
		} else if !o.skip && bytes.HasPrefix(o.line, []byte("data:")) {
			if len(o.data) > 0 {
				o.data = append(o.data, '\n')
			}
			o.data = append(o.data, bytes.TrimPrefix(o.line[5:], []byte(" "))...)
		}
		o.line, o.haveLine = o.line[:0], false
	}
	return false
}

func isTextDelta(data []byte, namedText bool) bool {
	if !namedText && !bytes.Contains(data, []byte("response.output_text.delta")) {
		return false
	}
	var event struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if json.Unmarshal(data, &event) != nil || event.Delta == "" {
		return false
	}
	return event.Type == "response.output_text.delta" || (event.Type == "" && namedText)
}
