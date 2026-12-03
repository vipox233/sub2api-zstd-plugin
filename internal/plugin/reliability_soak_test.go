package plugin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Linux /proc exposes anonymous spool files even after unlink. The Go runtime
// can cache splice pipes used by the in-process TCP proxy, so track socket and
// spool descriptors separately from the diagnostic total. -1 means unavailable.
func soakDescriptors() (total, sockets, spools int) {
	if runtime.GOOS != "linux" {
		return -1, -1, -1
	}
	const dir = "/proc/self/fd"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1, -1, -1
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		} // for example, ReadDir's own descriptor has already closed.
		switch {
		case strings.HasPrefix(target, "socket:["):
			sockets++
		case strings.HasPrefix(filepath.Base(target), "sub2api-zstd-") && strings.HasSuffix(target, " (deleted)"):
			spools++
		}
	}
	return len(entries), sockets, spools
}

type soakPeaks struct {
	goroutines, descriptors int
	heap                    uint64
}

func soakSampleUsage(stop <-chan struct{}, result chan<- soakPeaks) {
	peak := soakPeaks{descriptors: -1}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var memory runtime.MemStats
	for {
		select {
		case <-ticker.C:
			files, _, _ := soakDescriptors()
			peak.descriptors = max(peak.descriptors, files)
			peak.goroutines = max(peak.goroutines, runtime.NumGoroutine())
			runtime.ReadMemStats(&memory)
			peak.heap = max(peak.heap, memory.HeapAlloc)
		case <-stop:
			result <- peak
			return
		}
	}
}

// GOMAXPROCS=4 SUB2API_SOAK_TEST=1 go test ./internal/plugin -run '^TestSteadyProcessSoak$' -count=1 -v -timeout=3m
func TestSteadyProcessSoak(t *testing.T) {
	if os.Getenv("SUB2API_SOAK_TEST") != "1" {
		t.Skip("set SUB2API_SOAK_TEST=1 for the two-minute loopback transport soak")
	}
	const workers = 4
	const perWorker = 2400
	const total = workers * perWorker
	const event = "data: complete\n\n"
	initialFDs, initialSockets, initialSpools := soakDescriptors()
	initialGoroutines := runtime.NumGoroutine()
	var posts, rejections, connections, completed, reloads atomic.Int64
	executions := make([]atomic.Int32, total)

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, "incomplete upload", http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Simulate-415") == "yes" && r.Header.Get("Content-Encoding") == "zstd" {
			rejections.Add(1)
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		id, err := strconv.Atoi(r.Header.Get("X-Logical-Index"))
		if err != nil || id < 0 || id >= total {
			http.Error(w, "invalid request id", http.StatusBadRequest)
			return
		}
		executions[id].Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, event)
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	origin.StartTLS()
	t.Cleanup(origin.Close)
	tunnel, _ := localTunnel(t, origin, true) // Lose the first CONNECT before the origin sees a request.
	p := testPlugin(t, map[string]any{"max_body_bytes": 0, "max_in_flight": workers})
	localOriginTransport(t, p, origin, tunnel.URL)
	const phrase = "large context text "
	large := bytes.Join([][]byte{[]byte(`{"input":"`), bytes.Repeat([]byte(phrase), (9<<20)/len(phrase)+1), []byte(`"}`)}, nil)
	small := requestFixture(150)

	ctx, cancel := context.WithTimeout(t.Context(), 156*time.Second)
	defer cancel()
	send := func(worker, index int) error {
		if index%113 == 0 {
			settings := fmt.Sprintf(`{"max_body_bytes":0,"max_in_flight":4,"image_jpeg_quality":%d}`, 78+index%2)
			if err := p.ApplyConfig(ctx, []byte(settings)); err != nil {
				return err
			}
			reloads.Add(1)
		}
		body := small
		if index%31 == 0 {
			body = large
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, officialURL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.GetBody = nil // Match the host's single-pass gRPC input.
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Logical-Index", strconv.Itoa(index))
		if index%731 == 0 && worker == 0 {
			req.Header.Set("X-Simulate-415", "yes")
		}
		meta := oauthMeta(body)
		meta.ProxyURL = tunnel.URL
		meta.AccountID = int64(worker + 1)
		resp, err := p.RoundTrip(req, meta)
		if err != nil {
			return err
		}
		got, err := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		switch {
		case err != nil:
			return err
		case closeErr != nil:
			return closeErr
		case resp.StatusCode != http.StatusOK || string(got) != event:
			return fmt.Errorf("unexpected SSE or HTTP status %d", resp.StatusCode)
		}
		completed.Add(1)
		return nil
	}

	start := time.Now()
	stopSamples := make(chan struct{})
	samples := make(chan soakPeaks, 1)
	go soakSampleUsage(stopSamples, samples)
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			for n := range perWorker {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
				index := n*workers + worker
				if err := send(worker, index); err != nil {
					if ctx.Err() == nil {
						t.Errorf("request %d: %v", index, err)
					}
					cancel()
					return
				}
			}
		})
	}
	group.Wait()
	close(stopSamples)
	peak := <-samples
	p.Close()
	tunnel.Close()
	origin.Close()
	// Allow runtime-owned sync.Pool victims and asynchronous socket cleanup to drain.
	for range 2 {
		runtime.GC()
		time.Sleep(100 * time.Millisecond)
	}
	finalFDs, finalSockets, finalSpools := soakDescriptors()
	disk := p.stats.diskRequests.Load()
	t.Logf("elapsed=%s success=%d posts=%d rejected_415=%d reloads=%d origin_connections=%d disk_backed=%d goroutines_start_peak_end=%d/%d/%d fds_start_peak_end=%d/%d/%d heap_alloc_peak=%.1fMiB",
		time.Since(start).Round(time.Millisecond), completed.Load(), posts.Load(), rejections.Load(), reloads.Load(), connections.Load(), disk,
		initialGoroutines, peak.goroutines, runtime.NumGoroutine(), initialFDs, peak.descriptors, finalFDs, float64(peak.heap)/(1<<20))
	if completed.Load() != total || rejections.Load() == 0 || posts.Load() != total+rejections.Load() || disk == 0 || reloads.Load() != (total-1)/113+1 {
		t.Fatal("incomplete soak workload or unexpected upstream POST count")
	}
	for id := range executions {
		if n := executions[id].Load(); n != 1 {
			t.Fatalf("origin processed logical request %d %d times", id, n)
		}
	}
	if initialFDs >= 0 && finalFDs >= 0 && (finalSockets > initialSockets || finalSpools > initialSpools) {
		t.Fatalf("retained socket or spool descriptors: sockets %d -> %d, spools %d -> %d", initialSockets, finalSockets, initialSpools, finalSpools)
	}
	if p.inFlight.Load() != 0 || p.recent.totals().Complete2xx != total {
		t.Fatal("preparation slots or response accounting failed to settle")
	}
}
