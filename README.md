# kaguya-mitm-bilijump

A standalone `kaguya` Go MITM plugin that detects and skips embedded advertisements on Bilibili. It queries shared Bilijump ad intervals first, then falls back to an LLM using Bilibili subtitles or [optional audio transcription](docs/configuration.md#audio-transcription-asr) from OpenAI Whisper-compatible APIs, Cloudflare Workers AI, Gemini, or Google Cloud Speech-to-Text v2.

Client delivery adapts automatically to the detected App edition:

- **iOS ordinary 9.17.0+ (build `91700000`+)**: Preserves official Chronos. Delivers cached/cloud ad intervals as native manual chapters in `ViewProgress` — select the next content chapter to skip an ad (no automatic seek). When a local model finishes after `ViewProgress`, subsequent danmaku segments receive a plain-text reminder danmaku (`疑似广告 MM:SS–MM:SS：...`, no `airborne` action).
- **Recognized legacy clients (`bili-hd`, `bili-hd2`, `bili-inter`, older universal)**: Injects `airborne` cues (plus optional scrolling ad descriptions) and applies exact-version Chronos replacements.
- **Unknown client or resource versions**: Preserved untouched; the plugin never guesses a Chronos replacement.

See the [configuration and operation guide](docs/configuration.md) for full options, caching semantics, Cookie persistence, and operational details.

## Quick start

1. **Build with `kaguya`**: Add `bilijump:github.com/LostAttractor/kaguya-mitm-bilijump` to `kaguya`'s `plugins.cfg` and run `make` in the `kaguya` repository. See `docs/en/user-guide/build-by-yourself.md` in the `kaguya` source for Go workspace and multi-plugin build steps.

   > The module path and `kaguya` `v0.0.0` dependency are development placeholders; replace them with the real module path and a compatible `kaguya` version when publishing.

2. **Configure and trust the CA**: Install and trust the `kaguya` MITM certificate, then merge [examples/bilijump.kaguya](examples/bilijump.kaguya) into your `kaguya` configuration. Declare the plugin inside `plugins {}`, select the CA in `certificate {}`, set client scope in `mitm {}`, and configure your LLM endpoint, keys, and optional ASR or cloud settings.

3. **Check runtime status**:

   ```sh
   kaguya plugins bilijump status
   kaguya plugins bilijump status --json
   ```

   `status` displays subtitle sources, transcription model, cache hits, current stage, and detected ad intervals; `--json` outputs full task diagnostics.

## How it works

### Pipeline and scheduling

- **Lookup order**: Local cache -> shared cloud cache -> local recognition. Videos shorter than **120 seconds** are skipped.
- **Non-blocking by default**: Recognition runs in the background so danmaku responses do not wait for the model. Traditional `pull_mode=0` segments support a bounded wait via `wait_timeout`, and the first rewritable `pull_mode=1/2` segment table waits briefly for the cloud query (`cloud_timeout`) so cache hits apply immediately. See [danmaku loading](docs/configuration.md#how-danmaku-loads-when-the-model-is-slow) and [API cloud cache](docs/configuration.md#api-cloud-cache).
- **Subtitles vs. on-demand ASR**: Complete native subtitles trigger a single LLM call for the entire part. Without subtitles, optional ASR processes fixed **6-minute blocks** on demand: the first valid danmaku request authorizes the current block, and the first successful response in that block authorizes the next. Seeking targets the requested block directly without backfilling skipped gaps; playback/subtitle metadata alone creates no paid work.
- **Bounded context expansion**: On the ASR path, the model may request an adjacent 6-minute block via `need_context` without waiting for new danmaku demand. Each task allows at most **2 block extensions** and **3 LLM calls** (both extensions may go in the same direction), always limited to 2 blocks on each side of the original target. Cached blocks are reused directly; if context is still insufficient, the task fails explicitly instead of guessing.
- **Short danmaku intervals**: While recognition is pending on `pull_mode=1/2` clients (legacy airborne clients and iOS 9.17+ clients after a `ViewProgress` miss), 15-second boundaries are automatically inserted across the first **2 minutes** of the first-packet segment table (independent of `task_timeout`), leaving later original boundaries intact. See [short danmaku intervals](docs/configuration.md#short-danmaku-windows).

### Audio slicing (`ffmpeg` / `ffprobe`)

- **Only ASR requires system `ffmpeg`** (plus `ffprobe` when verifying a short decoded tail). Complete subtitles and whole-video cache hits invoke neither binary.
- All CDN reads still go through `kaguya`'s runtime HTTP client; `ffmpeg` and `ffprobe` read through a temporary loopback single-object bridge bounded by byte, request-count, and time budgets.
- Audio is aligned to media timestamps and cropped by sample count. Short decoded tails are padded with silence only when `ffprobe` confirms a declared track endpoint via a non-fragmented sample table or a complete flat DASH `sidx`; incomplete or indeterminate media fails explicitly.
- Missing Range support, missing `ffmpeg`, or exceeded budgets fail explicitly with no over-budget download fallback. Without a usable container index, `ffmpeg` may scan most or all of the audio track within budget. See [audio transcription (ASR)](docs/configuration.md#audio-transcription-asr).

### Skipping, safety, and caching

- **Single-call ad metadata**: The LLM returns ad intervals, `product_name`, and `ad_content` in one call using the upstream classification rules plus partial-ASR coverage instructions.
- **Partial vs. complete results**: Partial ASR results are marked `partial`, keep at most the current and next block in memory, offer manual-only skipping (`manual_partial`), and are never written to `cache_file` or the cloud. Only a single target covering the whole video counts as whole-video success; multiple partial blocks are never stitched together.
- **Ad-fraction and duration guardrails**: When merged ads reach **80%** of the current part's duration (or while duration is unknown), legacy delivery falls back to manual airborne cues (`该视频可能为广告视频，点击跳过` / `疑似广告片段，点击跳过`). Out-of-range intervals are strictly rejected rather than silently truncated; late metadata that invalidates intervals pauses further delivery. See [recognition and skipping policy](docs/configuration.md#recognition-and-skipping-policy).
- **Legacy cues and chapter delivery**:
  - Airborne cues keep the upstream top-fixed style (`mode=5`, font size 50), stable original cue timing, and manual-only catch-up cues for later intervals. When product info is available, a separate scrolling danmaku (`广告内容：产品名 — 摘要`, font size 25) appears at the ad's end without extra model calls.
  - Chapter delivery reuses already-valid results with known duration, awaits or queries the shared cloud cache within `cloud_timeout` when enabled, and never starts or waits for ASR/LLM recognition. Legacy and chapter clients share recognition under the same source/Cookie/video context while keeping separate delivery coverage and status (`danmaku` vs. `chapters`).
  - Both legacy and chapter rewrites revalidate after closing the upstream body and restore the original response if the result became stale; committed responses cannot be recalled. See [automatic and manual skipping](docs/configuration.md#automatic-and-manual-skipping).
- **Timeouts and budgets**: `task_timeout` (default `120s`, max 10 minutes) applies separately to subtitle preparation, each audio segment's fetch/slicing/ASR, and each LLM request (excluding queueing). Serialized LLM input is capped at **1 MiB** (explicit error on overflow); the in-memory transcript cache uses TTL/LRU with a **16 MiB** cap.
- **Reload sharing and persistence**: Reload generations of the same logical instance share captured persistent Cookies and completed whole-video `cache_file` results (bounded by the largest active `cache_entries` and **4 MiB**). Results keep original completion/expiry times and are reused only when their original lifetime fits the active `cache_ttl`; legacy ad cache entries without a completion time are discarded. Cookies and results each have an independent 1-second coalesced background save path with retry on failure. See [configuration](docs/configuration.md#configuration) and [Cookies and recognition limits](docs/configuration.md#cookies-and-recognition-limits).
- **Deployment caveats**: `ffmpeg`/`ffprobe` process memory is outside `kaguya`'s Go body budget; shutdown waits for in-flight synchronous disk I/O with no hard deadline; abrupt exit or persistent disk errors can lose unsaved state; real CDN indexing, Cloudflare WAV decoding, client prefetching, and real App end-to-end compatibility still require deployment verification.

## Development and testing

After configuring a Go workspace containing `kaguya` and this plugin, run the offline test suite:

```sh
make test
make check
make fuzz FUZZTIME=30s
```

- `make check` verifies formatting, runs `go vet`, and executes full race-detector tests.
- `make fmt` normalizes Go formatting recursively; pass `TEST_ARGS` to filter tests or enable coverage.
- `make fuzz` runs each fuzz target for `FUZZTIME`, checking protobuf raw-byte preservation, short-interval trimming, body memory release, ad interval validation, and millisecond rounding boundaries. Failing inputs are saved by Go under each package's `testdata/fuzz`.
- All unit and integration tests use offline fixtures without calling real Bilibili accounts or paid models. Media-slicing integration tests generate small local audio fixtures using system `ffmpeg`; they skip cleanly when `ffmpeg` is absent and must be run when accepting ASR changes.

## Code layout

| Directory / entry point | Responsibility |
| --- | --- |
| [bilijump.go](bilijump.go) | Public `Plugin`, `Configure`, and `Commands` entry points keeping the host import path stable |
| [internal/engine](internal/engine) | Configuration, lifecycle, task scheduling, subtitle/ASR/LLM requests, caches, delivery status, and CLI |
| [internal/biliwire](internal/biliwire) | Bilibili protobufs, unary success checks, SDK codec adaptation, and danmaku reading/writing |
| [internal/timeline](internal/timeline) | Ad interval validation/merging, video duration handling, and skip-time calculations |
| [internal/session](internal/session) | Cookie selection, client isolation, expiry, and persistence |
| [docs](docs), [examples](examples) | Configuration guide and example `kaguya` snippet |

The root package connects the host plugin interface to `engine`. `engine` composes the three feature packages, `biliwire` depends on `timeline` for danmaku timing, and feature packages never depend on `engine`. Unit tests sit alongside their implementation; public host integration tests live in the root directory; cross-generation integration tests live in `internal/engine`; shared cache fixtures live in `internal/engine/testdata`.

## Codec and body-budget contract

HTTP decoding and gRPC framing use the host's `component/plugin/codec`, with wire buffers, decoded payloads, and compression workspaces all sharing the body memory budget:

- **Size caps**: Raw request snapshots are capped at **64 KiB**; raw responses and decompressed payloads/messages are capped at **4 MiB**.
- **Unary validation**: Business logic accepts unary calls only — it confirms exactly one decoded message and rechecks `Grpc-Status` across response headers and trailers after real EOF. A missing status remains compatible; nonzero status, multiple messages, unknown encoding, truncation, read errors, or insufficient budget preserve the original wire representation with no business side effects.
- **Compression**: HTTP accepts `identity` and `gzip` only. Compressed gRPC frames default to `gzip` when `Grpc-Encoding` is absent, without overriding an explicit header.
- **Ownership and accounting**:
  - `biliwire.ReadResponse` returns a `*codec.Message` owned by the caller (who must close it); `Payload()` returns a borrowed slice. Keep the request message alive across `next` until response observation completes.
  - `ReadMessage` and `DecodeHTTP` consume the supplied budget `View` even on failure paths.
  - `WriteResponse` builds a `flag=0` frame via `GRPCFrame` within budget; on success it replaces the representation, strips `Grpc-Encoding`, and disables caching.
  - Compression workspaces require extra headroom — a 1 MiB budget sufficient for small identity messages does not guarantee decompression. On rejection, original bytes are replayed without automatically raising the budget.
- **Validation boundary**: External responses are validated at protocol and API entry points so internal flows operate on validated data; plugin configuration is validated once in `Configure`.
