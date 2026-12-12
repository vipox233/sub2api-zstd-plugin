# Development

Use Go 1.27.3. The repository pins dependencies in go.mod and go.sum. The default build uses the checked module versions or the local vendor tree when present. Run make vendor after a clean checkout before using the offline test commands below.

```sh
GOFLAGS='-mod=vendor -p=1' go test ./... -count=1 -timeout=120s
GOFLAGS='-mod=vendor -p=1' go vet ./...
node --test tests/ui-contract.test.cjs
GOMAXPROCS=4 go test ./internal/plugin -run '^$' -bench '^BenchmarkOutboundPreparation$' -benchtime=3x -count=1
SUB2API_LARGE_TEST=1 GOFLAGS='-mod=vendor -p=1' go test ./internal/plugin -run '^TestLarge512MiBAndUnlimited$' -count=1 -v -timeout=180s
make build
SUB2API_TEST_PLUGIN_BINARY="$PWD/dist/bin/linux-amd64/openai-upstream-zstd" go test -mod=vendor ./internal/plugin -run '^TestPluginSubprocessOfficialV1Protocol$' -count=1
```

Use an independent publisher key for your own builds and register its public key in the host.
Private signing keys must stay outside release artifacts and the Sub2API runtime data directory.

## Reuse the CI checks

`ci.yml` calls `checks.yml` on pull requests, pushes to `main` and manual runs. A new run for the same ref cancels the older one. Other workflows in this repository can call the same checks from a job.

```yaml
jobs:
  checks:
    uses: ./.github/workflows/checks.yml
```

The shared job runs Go vet, Go race tests, UI contract tests and the static Linux amd64 build. It uses read-only repository access.

## Request preparation

The image limit applies to the original body. The Zstd limit applies to the body selected after image edits. Zero permits any body size. For an unknown length with only finite active limits, the plugin keeps the prefix through the larger limit and streams the rest as received when that limit is crossed.

A preparation slot covers reading, image processing and Zstd encoding for requests over the larger of 64 KiB and `min_body_bytes`, and for unknown lengths. The default is four slots. Known small bodies prepare inline. Upload and response-header waiting begin after the slot is released. The host's own request admission continues to govern concurrent uploads.

Raw and encoded buffers independently spill to anonymous files after 8 MiB. Known large bodies write directly to disk. ReadAt-based cursors support the single identity retry on HTTP 415 and a two-minute Zstd cooldown. Reader leases keep file descriptors alive while the HTTP transport is reading. A compressed request with fallback disabled releases the original body and drops its replacement references during preparation.

Zstd uses one encoder worker per request, all-literal entropy compression and the configured level and window. The default is level 5 with an 8 MiB window. The Go encoder groups the configured levels into three modes. The pool retains up to four idle encoders. The executable sets a 1 GiB soft GC target. The host manages its own request-body memory.

## Image optimization

The last image-bearing input item sets the cutoff. Every image in that item remains current, even when followed by text. The default `image_history_mode` is `off`, which validation omits from persisted JSON for downgrade compatibility. Earlier items can opt into `fit540` (Q60 cap) or `fit360` (Q48 cap). The original-size profile takes precedence. The 720p and history profiles use area resampling for small strokes. Existing 1080p and 1440p profiles keep their original scaler. Static WebP uses the PNG source limits and background. The RIFF scanner checks animation, chunk lengths and EXIF before decoding.

The scanner records up to 2048 image URL spans while validating the rest of the JSON. Collected edits still apply when more image parts follow. The source SHA-256 covers decoded image bytes. The cache key also includes the effective geometry, quality, savings floor and applicable transparency background. The in-memory LRU holds up to 128 MiB of encoded URLs and 1024 entries, expiring entries after six idle hours. It stores successful replacements and deterministic skips. Concurrent misses share one encode with its own timeout and pin on the source buffer. Each request waits within its own image budget and can leave independently.

The source checks cap compressed file size, dimensions and total pixels. The JPEG encoder stops when its result would miss the configured savings floor, which defaults to 8 KiB. Edits share the encoded URL strings and are applied in original JSON byte order. An in-flight request can still hold a string after LRU eviction. A configuration or codec change can change the representation of an existing image.

## Statistics

Each logical request has one record. `final_bytes` reports bytes consumed by the transport on the last attempt. `wire_bytes` covers all attempts including portions read before a 415 response. These are HTTP body counters. Recent records contain sizes, counts, timings and skip reasons. A request-size skip is recorded at request level before scanning, so the image count is unknown for those records.

## Publish a signed release

The repository's [Signed release workflow](../.github/workflows/release.yml) checks the version in `manifest.source.json` on pushes to `main` and manual runs. When the version has no Release, it runs the shared checks, builds and packages the Linux amd64 binary, verifies its SHA-256, and publishes the signed package and publisher metadata. The signing job uses the `PLUGIN_SIGNING_KEY` secret in the `release` environment. Maintain the existing publisher identity for upgrades. Existing releases are skipped.

### Manual build and verification

For an independent build or manual release, use a Linux amd64 checkout of the commit that passed CI, with Python's `cryptography` package installed and a publisher key outside the checkout. The final `gh release create` command is only needed for authorized manual publication.

```sh
release_version=$(python3 -c 'import json; print(json.load(open("manifest.source.json"))["version"])')
release_asset="openai-upstream-zstd-${release_version}-linux-amd64.s2plugin"
make pack PRIVATE_KEY=/private/outside/source/publisher.pem
go run ./tools/checkpackage --host-version 0.2.23 \
  --package "dist/$release_asset" --public-key dist/publisher-public-key.txt
(cd dist && sha256sum "$release_asset") > "dist/$release_asset.sha256"
gh release create "v$release_version" "dist/$release_asset" "dist/$release_asset.sha256" \
  dist/publisher-public-key.txt dist/trusted-publisher.yaml \
  --target "$(git rev-parse HEAD)" --generate-notes
```

`checkpackage` verifies the signature and starts the plugin with the SDK host emulator. Use a separate OAuth test account or isolated gateway to measure real cached tokens, OCR and time to first token.

`checkpackage` writes a single-line JSON report to stdout (`--verify-only` checks signature and compatibility without starting the Linux amd64 binary). Archive local validation reports under `dist/`. Historical v1.1.0 results remain summarized in [validation.md](validation.md) and the Git history.
