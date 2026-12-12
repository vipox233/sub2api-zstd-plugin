# Release validation

<a id="repeated-upload"></a>

## 1.7.0 repeated uploads at 5 Mbps

Go 1.27.3 on Linux amd64, GOMAXPROCS=2. One timed transfer per cell, synthetic images at 1920 × 1080, alternating user and tool output items, Zstd level 5, image cache warmed. The receiver counts HTTP body bytes and paces consumption to 625,000 B/s over loopback TLS. It replies immediately with a text delta. Timing starts at plugin entry and ends when the full event arrives. The test excludes the external proxy, model inference, host IPC and client rendering.

| Fixture | Input JSON | 1.6.0 Q78 | 1.7.0 history only | Low bandwidth | Minimum traffic |
|---|---:|---:|---:|---:|---:|
| 6 PNG screens | 26,750,270 B | 1,647,359 B | 562,182 B | 339,048 B | 195,436 B |
| Time to local text | | 2,791 ms | 1,027 ms | 666 ms | 430 ms |
| 11 textured JPEGs | 24,981,987 B | 11,048,607 B | 2,190,866 B | 1,452,180 B | 504,656 B |
| Time to local text | | 17,981 ms | 3,629 ms | 2,458 ms | 937 ms |

History only keeps the regular 1080p and tool 1440p profiles, reducing older images to 540p. The two presets use 720p for the latest group with Q68 and Q60 respectively, and older images at 540p Q60 and 360p Q48. Minimum traffic cold preparation alone took 779 ms (PNG) and 1,084 ms (JPEG), compared with 112 and 125 ms on a warm cache. New images, large text histories and cache eviction change these results. Lower resolution costs fine detail. A change to an older image can also affect model prefix caching.

```bash
GOMAXPROCS=2 go test ./internal/plugin -run '^$' -bench '^BenchmarkRepeatedUpload5Mbps$' -benchtime=1x -count=1 -timeout=180s
```

For 1.6.0, copy `internal/plugin/repeated_upload_bench_test.go` into a clean checkout of `0681d2b` and select `-bench '^BenchmarkRepeatedUpload5Mbps$/./^base$'`.

## 1.6.0 transport candidate

Go 1.27.3 on Linux, baseline `fa10bbc`. Loopback HTTP/1.1 over TLS, a CONNECT proxy, and an HTTP/2 peer injecting real RST_STREAM frames. Each fault case ran 20 times under the race detector. Handlers count requests after receiving the intended body.

| Scenario | Baseline | Candidate |
|---|---:|---:|
| First CONNECT dropped, prepared compressed POST recovers | 0/20 | 20/20 |
| First CONNECT dropped, one-shot plaintext POST recovers | 0/20 | 20/20 |
| SOCKS5 replies host-unreachable, then accepts the next tunnel | 0/20 | 20/20 |
| SOCKS5h replies connection-refused, then accepts the next tunnel | 0/20 | 20/20 |
| Stale reused HTTP/1.1 connection, first write returns zero and reset | 0/20 | 20/20 |
| HTTP/2 REFUSED_STREAM after reading the body, then success | 0/20 | 20/20 |
| HTTP/2 INTERNAL_ERROR, peer receives exactly one POST | 20/20 | 20/20 |
| POST received, reply lost, no duplicate (plain, Idempotency-Key, X-Idempotency-Key) | 60/60 | 60/60 |
| 415 on route A preserves compression on route B | 0/20 | 20/20 |
| Encoding-only hot reload reuses warm connection with another stream open | 0/20 | 20/20 |

The upload watchdog, cancel vs header timeout, truncated response, unrecoverable CONNECT authentication failure, and old-pool reclamation have separate tests. A plaintext default-transport test matched 3,876 bytes accepted by socket Write to 3,876 bytes observed at the receiving TCP socket, including 3,314 HTTP payload bytes.

A real HTTP/1.1 transport over a full-duplex pipe returned 200 and an SSE event before the upload completed. With virtual time, a peer that stopped reading triggered `UPLOAD_IDLE` with one dial and released the upload. Four minutes of progressing upload followed by five quiet minutes of response streaming completed. Both cases and the existing watchdog tests passed 30 race-detector runs.

SOCKS5 and SOCKS5h loopback peers verified authenticated proxy negotiation, remote target DNS and end-to-end origin TLS. A temporary host-unreachable or connection-refused reply recovered with two handshakes and one origin POST. A permanent ruleset denial used one handshake and zero origin POSTs. A silent handshake timed out at 60 seconds and an established tunnel stayed usable after 120 seconds of silence. Each case passed 20 race-detector runs.

The pinned Go 1.27.3 HTTP/2 transport retries REFUSED_STREAM and does not retry a peer PROTOCOL_ERROR or INTERNAL_ERROR on an accepted POST. All three reset cases passed 30 race-detector runs. The test counts full request bodies at the peer.

Two concurrent requests shared 625,000 recipient body bytes/s. The TLS origin emitted its first SSE byte after consuming each request. Three interleaved runs of ten request pairs per version, GOMAXPROCS=4. Medians below. The allocation benchmark includes both clients and the fake origin.

| Metric | Baseline | Candidate |
|---|---:|---:|
| Original / peer-received body, per POST | 262,156 / 98,368 B | 262,156 / 98,368 B |
| First SSE byte, per POST (Zstd) | 319.0 ms | 321.4 ms |
| Allocations / request pair | 476 | 568 |
| Allocated bytes / request pair | 4,061,841 | 4,069,635 |
| Process CPU over timed program incl. warmup | 0.218 s | 0.242 s |
| Peak process RSS | 58,740 KiB | 59,180 KiB |

A separate 120.4-second soak completed 9,600/9,600 logical requests across four clients/accounts, with 85 configuration applications, 233 disk-spooled requests, and one 415 fallback. Each logical ID reached the simulated business handler once. Four TLS connections served the run. Open file descriptors were 6 initially, peaked at 25, and returned to 6 after shutdown. Goroutines returned from 33 to 2. Sampled peak Go HeapAlloc was 78.3 MiB.

Reproduce with `go test -race ./internal/plugin` and `GOMAXPROCS=4 go test ./internal/plugin -run '^$' -bench '^BenchmarkShared5MbpsUpload$/zstd=true$' -benchtime=10x -count=3`. The four-client soak runs with `SUB2API_SOAK_TEST=1 GOMAXPROCS=4 go test ./internal/plugin -run '^TestSteadyProcessSoak$' -count=1 -timeout=4m -v`. For the baseline, copy the fault fixtures and benchmark into a separate checkout and omit candidate-only telemetry assertions. All upstreams in these fixtures run locally.

## v1.5.0

Run the same `BenchmarkOutboundPreparation` fixture on `main` at `8c7fcd0` and on the refactor. Use Go 1.27.3 on Linux amd64, `GOMAXPROCS=4` and `-benchtime=3x`. The runs below used an AMD EPYC 9V74 worker. Enable image optimization in both runs and use each version's remaining defaults. The history sample primes the first turn before measuring the next one. Other samples use a fresh optimizer for each iteration.

| Synthetic request | Original JSON | HTTP body bytes, before → after | JSON bytes saved, before → after | Local time, before → after |
|---|---:|---:|---:|---:|
| Single 4K screenshot | 17,316,446 B | 425,832 → 324,253 B | 97.54% → 98.13% | 561 → 449 ms |
| Four screenshots in history | 30,922,715 B | 12,457,724 → 1,135,586 B | 59.71% → 96.33% | 149 → 68 ms |
| Six 4K screenshots | 104,013,090 B | 78,026,822 → 1,646,737 B | 24.98% → 98.42% | 429 → 1,168 ms |
| Long text with a repeated prefix | 3,670,028 B | 2,746,214 → 2,157,889 B | 25.17% → 41.20% | 27.8 → 17.4 ms |

Local timing includes preparation and reading the body into a mock transport. At 5 Mbps, the six-image sample's payload alone would take about 125 → 2.6 seconds to send. Production first-token latency, OCR and upstream prompt-cache behavior depend on the actual requests and upstream.

To reproduce, copy `internal/plugin/bandwidth_bench_test.go` to the baseline checkout and run the same command in each checkout.

```sh
GOMAXPROCS=4 go test ./internal/plugin -run '^$' -bench '^BenchmarkOutboundPreparation$' -benchtime=3x -count=1
```

## v1.3.0

The Go and UI regression suites cover JPEG and opaque PNG, all size presets, portrait and long-image geometry, the 32 KiB boundary and zero setting, saved configuration migration, and protected-image passthrough. They also check exact JPEG recovery after restart, legacy PNG decisions saved by v1.2.x, byte-local JSON edits and the HTTP 415 retry body.

In a synthetic 8000 × 6000 JPEG probe, the 30,121,880-byte source became a 1440 × 1080 JPEG of 332,574 bytes. The final zstd body was 330,160 bytes. These figures describe the generated test image.

## v1.2.2

Go 1.27.3 on Linux amd64. The signed package passed startup, health and zstd self-test with the SDK host emulator configured for Sub2API 0.2.23. Its publisher public key matches v1.1.0.

- Go tests and vet passed. The UI contract suite passed 10 checks.
- Verified byte-local image edits, history replay and recovery after process restart with test KV and a busy encoder, session wait cancellation, 415 replay, image failure passthrough, threshold equality and fit without cropping.
- Verified SHA-256 after zstd decoding for 512 MiB under its configured limit and 513 MiB with the unlimited setting.

Synthetic screenshot probes compared final zstd payload bytes with the image stage disabled and enabled.

| Sample | zstd alone | JPEG and zstd | Reduction |
|---|---:|---:|---:|
| 2560 × 1440 panel | 5,945,210 B | 1,215,267 B | 79.6% |
| 3840 × 2160 panel | 13,325,230 B | 2,719,563 B | 79.6% |
| 3840 × 2160 color | 13,280,901 B | 2,184,330 B | 83.6% |

Reproduce with `SUB2API_IMAGE_BENCH=1 go test -mod=vendor ./internal/plugin -run '^TestImageBandwidthProbe$' -count=1 -v`. A real OAuth test is needed to measure screenshot recognition, actual time to first token and upstream cache usage.

## v1.1.0

Built on Linux amd64 using the pinned Go 1.27.3 toolchain and vendored dependencies.

- Full unit/protocol regression suite: passed.
- Go vet: passed.
- UI bridge/configuration logic: 10 tests passed.
- 512 MiB known-length body at a 512 MiB cap: compressed, decoded and SHA-256 matched.
- 513 MiB unknown-length body with max_body_bytes=0: compressed, decoded and SHA-256 matched.
- Real anonymous-file disk spooling, large 415 retry, no-gain byte preservation, cancellation, config reload and queue wake-up: passed.
- Selected concurrency/cancellation/disk tests under the Go race detector: passed.
- Built executable launched with official-v1-compatible host emulator; config, health and local forwarding: passed.
- Final signed package independently verified and extracted, then its executable started and self-tested: passed.
- Tampered UI in the signed package: rejected.

Large tests use synthetic repeated text and never allocate the full input on the plugin heap. Their compression ratios and point-in-time heap readings are not predictions for real multi-image requests or total process/container memory.

The source tree includes the complete test code and logs. UI tests are VM-based logic tests, not an authenticated real-host browser session. No authenticated OpenAI requests were sent. Production Sub2API was not modified, restarted or installed with this plugin. Host compatibility remains declared as untested; do not confuse a v1 protocol emulator with a full production-host integration test.
