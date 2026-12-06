# Bilijump Configuration and Operation

`bilijump` queries shared ad intervals first; on a miss, it sends Bilibili subtitles (or optional audio transcriptions) to an LLM to detect embedded ads, then delivers skip instructions via mobile danmaku (`airborne` actions on legacy clients) or native manual chapters (iOS ordinary 9.17.0+).

Protocol and recognition details follow these community references (which may need re-verification as Bilibili clients evolve):

- Recognition flow: [Bilijump browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js)
- Danmaku fields and actions: [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js) (this plugin runs its own queue, prompt, and cache; no sgmodule is needed)
- Mobile metadata fields: [bilireq protobuf definitions](https://github.com/SK-415/bilireq/blob/4151478d2765eebe8d91280685b462bdab56e9ea/bilireq/grpc/protos/bilibili/community/service/dm/v1/dm.proto)

## Configuration

Before enabling the plugin, install and trust the `kaguya` MITM certificate following `docs/en/configuration/certificate.md` in the `kaguya` source. See [examples/bilijump.kaguya](../examples/bilijump.kaguya) for a complete template.

- Place `bilijump { ... }` blocks inside top-level `plugins {}`.
- Select the CA in `certificate {}` and configure client admission in `mitm {}`.
- Provide environment-based keys through the `kaguya` **process environment** — when running as a system service, set them in the service environment rather than only in an interactive shell.

### LLM endpoint and request format

- `api_url`: Full Chat Completions URL (the plugin does not append a path). Supports HTTPS providers and self-hosted local HTTP endpoints.
- **Request contract**: Sends `model`, `messages`, `stream: false`, and `max_completion_tokens: 8192`; reads `choices[0].message.content`.
- **Required message order**: `system` (fixed rules) -> one or more `user` messages (video metadata and subtitles/transcriptions gathered so far) -> final `system` message (current target). If the provider rejects this order, an explicit error is returned without auto-probing or protocol switching.
- **Completion check**: Truncated or incompletely finished responses are never published as results.
- **Credentials**: Use `api_key` or `api_key_env` (mutually exclusive), and `cookie` or `cookie_env` (mutually exclusive). Unauthenticated local models can omit the API key.

### Timeouts, workers, and cache limits

| Option | Default | Allowed range / limits | Behavior |
| --- | --- | --- | --- |
| `task_timeout` | `120s` | Up to `10m` | Per-stage budget applied separately to (1) subtitle preparation, (2) each audio segment (metadata, reads, `ffmpeg` slicing, ASR), and (3) each LLM call (including context expansion). Excludes queueing, cancels active calls/subprocesses on expiry, and does not control short danmaku intervals. Duration lookups on cached entries have their own budget; cloud queries use `cloud_timeout`. |
| `wait_timeout` | `0s` | `0s` to `task_timeout` | Applies only to `pull_mode=0` fixed-segment requests, waiting for the current shared task (complete or partial) — not later intervals or whole-video coverage. Ignored by `pull_mode=1/2`. See [danmaku loading](#how-danmaku-loads-when-the-model-is-slow). |
| `workers` | — | `1`–`16` | Background recognition worker concurrency. |
| `queue_size` | — | `1`–`1024` | Pending task capacity. When full, current danmaku passes through normally and later requests can retry enqueueing. |
| `cache_entries` | `512` | At least `workers + queue_size`, max `8192` | Max entries for per-generation task tables and input cache. |
| `cache_ttl` | `24h` | Up to `30d` | Validity lifetime for cached whole-video results and in-memory transcripts. |
| `retry_after` | — | `1s` to `cache_ttl` | Backoff interval for retryable failures and Bilibili API cooldowns. |

`wait_timeout` and `task_timeout` are `plugins.bilijump` settings unknown to the `kaguya` host. They are unrelated to the Surge plugin's `script_timeout` or sgmodule `timeout`, which govern JavaScript execution.

### Result cache and reload sharing

Set `cache_file` to persist completed whole-video results on disk (relative paths resolve against `KAGUYA_LOCATION_CACHE`). Without `cache_file`, results live only in the current instance's memory.

- **File format and safety**: Written atomically with mode `0600`. Stores hashed keys, ad intervals and descriptions, known durations, ASR coverage endpoints (when available), completion times (`completed_at`), and expiry times — never Cookies, API keys, or subtitles. If an existing file cannot be read or decoded at startup, the plugin retries the read before writing rather than overwriting it with an empty snapshot. Use distinct files for distinct instances or processes.
- **What gets cached**: Complete successful whole-video results, including empty ad lists (`ads: []`). Changes to the model, endpoint, prompt, client source, or Cookie invalidate reuse. `partial` results stay in memory only (at most the current and next block, each with its original expiry, no arbitrary-chunk index, never written to disk or cloud). Failures, missing subtitles, and credential errors are never cached as "no ads".
- **TTL and age validation**: Persistent entries must have a valid `completed_at`, must not be expired, and must have an original lifetime (`expires_at - completed_at`) no longer than the active generation's `cache_ttl`. Neither cache hits nor duration updates extend TTL, and entries rejected after shortening `cache_ttl` never become valid again. Legacy ad cache entries without `completed_at` are discarded and re-queried or re-recognized (Cookie files are unaffected).
- **Reload generations**: Within the same host, reload generations sharing base directory, plugin type, and instance ID share captured persistent Cookies — and when `cache_file` matches, completed whole-video persistent results (never `partial` results). The new generation starts before the old one drains and closes: late logouts or account switches become visible immediately, and late completed results merge by key rather than overwriting the table. Config, fallback Cookies, active tasks, subtitle input, metadata, and danmaku delivery records stay private to each generation. Unchanged instances are reused directly.
- **Shared budget and revocation**: Shared result storage is capped by both the largest `cache_entries` across active generation leases and **4 MiB** of encoded bytes (each generation's private task table still follows its own `cache_entries`). Preparing a configuration does not enlarge the shared budget; exiting generations shrink it back, keeping the final budget until the final flush completes. LRU eviction keeps complete records (ties broken deterministically by key; ad arrays are never truncated). The shared cache is the single source of truth: once replaced, evicted, expired, or revoked, old results held by any generation stop being delivered or uploaded and cannot be refilled from local task records.
- **Background persistence**: Whole-video updates and duration corrections apply to memory first. Cookies and results each run an independent serial maintenance path that attempts a merged save every **1 second**, retries on failure, and performs an independent final flush when the last reference closes. Shutdown must wait for in-flight synchronous I/O (with no hard deadline on stuck storage); abrupt termination or persistent disk errors can lose unsaved updates.

### In-memory transcript cache

When native subtitles or ASR segments succeed, the timestamped text, actual coverage, title, duration, and source enter an **in-memory transcript cache** before the LLM call:

- **Reuse on LLM failure**: If the LLM returns `429`, `5xx`, or times out, later requests after `retry_after` reuse cached transcriptions directly instead of re-running ASR. New demand transcribes only missing ranges, and newly obtained native subtitles can replace partial transcriptions. The cloud cache is still queried before local recognition.
- **Order and gaps**: Partial fragments append in acquisition order; seek gaps stay explicitly unknown, and whole-video coverage is never inferred from the first and last lines.
- **Budgets**: Follows `cache_ttl` (default `24h`) and `cache_entries` (default `512`), plus a **16 MiB** total memory cap (LRU eviction) and a **1 MiB** cap on serialized video data per LLM submission (fails explicitly without silent truncation; separate from provider token limits).
- **Isolation and lifecycle**: Entries are isolated by video, client, Cookie and recognition configuration. Significant duration changes invalidate cached transcripts. Access and appends preserve the original TTL. An in-flight task cannot restore an expired or evicted fragment. Google Cloud can also retain completed 60-second chunks here to resume a failed window. They share the same expiry and eviction limits, and the model sees the window only after it completes.
- **Volatility and diagnostics**: Kept only in instance memory (never written to `cache_file`, Cookie storage, or cloud) and cleared on stop, close, or restart. Logs show `using cached transcript`, and JSON status reports `transcript_cached: true` and `metadata_source: transcript_cache` (without subtitle text).

## Audio transcription (ASR)

ASR is disabled by default. When `asr_provider` is configured, native Bilibili subtitles are still preferred — ASR runs only when subtitles are confirmed absent, empty, or unavailable due to login conditions. Language detection is automatic. You still need `api_url` and `model` for ad recognition; cloud cache hits and native subtitles never invoke ASR.

### OpenAI-compatible provider

Add these options inside `bilijump {}`:

```text
asr_provider: openai
asr_api_url: 'https://api.openai.com/v1/audio/transcriptions'
asr_api_key_env: 'BILIJUMP_ASR_API_KEY'
# Or set the key inline (comment out asr_api_key_env above):
# asr_api_key: 'YOUR_OPENAI_API_KEY'
asr_model: 'whisper-1'
```

- `asr_api_url` is the full transcription URL (defaults to OpenAI's endpoint above; no path is appended). Supports compatible third-party or unauthenticated local HTTP services.
- `asr_model` defaults to `whisper-1`. Audio uploads as 16 kHz mono 16-bit PCM WAV via multipart with `response_format=verbose_json` and `timestamp_granularities[]=segment`. See the [OpenAI transcription API documentation](https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create).
- **Why not `gpt-transcribe`?** Ad localization requires segment timestamps. The [GPT Transcribe](https://developers.openai.com/api/docs/models/gpt-transcribe) example returns plain text and language without segment timestamps, whereas the [official timestamp guide](https://developers.openai.com/api/docs/guides/speech-to-text#timestamps) uses `whisper-1`.

### Cloudflare Workers AI

Add these options inside `bilijump {}`:

```text
asr_provider: cloudflare
asr_api_url: 'https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/run'
asr_api_key_env: 'BILIJUMP_CF_AI_TOKEN'
# Or set the token inline (comment out asr_api_key_env above):
# asr_api_key: 'YOUR_CLOUDFLARE_API_TOKEN'
asr_model: '@cf/openai/whisper-large-v3-turbo'
```

- `asr_api_url` ends at `/ai/run`; the plugin appends `asr_model`. Use your own account ID and a Workers AI API Token (independent of `cloud_api_key`).
- Supported models:
  - [`@cf/openai/whisper-large-v3-turbo`](https://developers.cloudflare.com/workers-ai/models/whisper-large-v3-turbo) (default): Base64 JSON upload; reads `result.segments`.
  - [`@cf/openai/whisper`](https://developers.cloudflare.com/workers-ai/models/whisper): Binary audio upload; reads `result.words` and merges adjacent words into short timed lines on the original video timeline.

### Gemini (Google AI Studio)

```text
asr_provider: gemini
asr_api_key_env: 'GEMINI_API_KEY'
```

Defaults to [Gemini 3.5 Transcribe](https://aistudio.google.com/docs/transcribe) (`asr_model: 'gemini-3.5-transcribe'`) at `https://generativelanguage.googleapis.com/v1beta/interactions`. The plugin sends the key in `x-goog-api-key` and the WAV inline, with `store: false` and verbatim word timestamps. A custom endpoint must use HTTPS.

### Google Cloud Speech-to-Text v2

```text
asr_provider: google_cloud
asr_api_url: 'https://us-speech.googleapis.com/v2/projects/YOUR_PROJECT_ID/locations/us/recognizers/_:recognize'
asr_google_credentials_env: 'BILIJUMP_GOOGLE_CREDENTIALS'
# asr_language: 'cmn-Hans-CN'
```

- Use the full HTTPS [synchronous recognize URL](https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v2/projects.locations.recognizers/recognize). Replace `YOUR_PROJECT_ID` and choose a region that supports the model and language. `_` selects the implicit recognizer. Named recognizers also work; the request replaces their default recognition config so that every response uses the requested model, language and word offsets.
- Defaults: `asr_model: 'chirp_3'`, `asr_language: 'auto'`. [Chirp 3](https://docs.cloud.google.com/speech-to-text/docs/models/chirp-3) detects the dominant language. For another model, select a language code and region that support word timestamps.
- Set `BILIJUMP_GOOGLE_CREDENTIALS` in the Kaguya service environment to the **JSON contents** of an `authorized_user` or `service_account` credential. The plugin obtains and refreshes access tokens on demand. Routine access-token renewal reuses cached recognition results. Replacing the underlying grant or service-account key starts a separate cache.
- For a short test, supply the output of `gcloud auth print-access-token` through `asr_api_key_env` or `asr_api_key` in place of `asr_google_credentials_env`. A static token expires, requires a configuration reload with a fresh value, and has its own cache identity.
- Enable the Speech-to-Text API in the URL's project. The token needs the `cloud-platform` scope. Its principal needs `speech.recognizers.recognize` on the recognizer and [`serviceusage.services.use` on the quota project](https://docs.cloud.google.com/docs/quotas/set-quota-project), which the plugin sets to the URL's project via `x-goog-user-project`.
- The [synchronous limit](https://docs.cloud.google.com/speech-to-text/docs/quotas) is 60 seconds or 10 MB, whichever comes first. Each decoded window is sent as consecutive WAVs of at most 60 seconds within one `task_timeout`. A word at a chunk boundary may be split. After a retryable error, new demand for the same window resumes at the first unfinished chunk while its progress is cached. Word offsets map back to video time. Silent chunks count toward coverage, and an entirely silent window skips ad recognition.

### Common ASR options

| Option | Default | Meaning |
| --- | --- | --- |
| `asr_provider` | unset | `openai`, `cloudflare`, `gemini`, or `google_cloud`; ASR is disabled when unset |
| `asr_api_key` / `asr_api_key_env` | unset | Separate transcription key or process environment variable (mutually exclusive) |
| `asr_google_credentials_env` | unset | Environment variable containing refreshable Google Cloud OAuth credential JSON. Choose this or a static token. |
| `asr_max_audio_bytes` | `25165824` (24 MiB) | Caps both cumulative CDN reads and the decoded WAV per slice, before Google Cloud chunking (`1`–`26214400` bytes). A 6-minute WAV is ~11 MiB. |

### Audio fetching, slicing, and tail verification

- **Stream selection**: Reuses lower-bitrate DASH AAC/M4A audio candidates (`base_url` and `backup_url`) passively observed from `PlayView` / `PlayViewUnite` first, falling back to `/x/player/wbi/playurl` when unavailable or rejected by CDN mirrors. Downloads over HTTPS only from `bilivideo.com` or `bilivideo.cn` subdomains with no Cookies or API keys, trying up to 4 candidate mirrors on CDN/transport failures. Audio and upload bodies share the host memory budget, release when the task ends, and are never written to disk.
- **External binaries and loopback bridge**: **Only ASR requires system `ffmpeg`; verifying a short decoded tail also requires `ffprobe`.** Native subtitles and whole-video cache hits invoke neither binary. Both tools access a temporary loopback single-object HTTP bridge backed by `kaguya`'s runtime client so signed URLs never enter subprocess arguments.
- **Slicing and Range validation**: Targets **6-minute blocks** with up to **2 seconds** of edge overlap (existing coverage is not retranscribed beyond that overlap). Probing, header inspection, and media reads share the byte, request-count, and time budgets. The bridge validates HTTP `206` responses, byte ranges, and object identity:
  - Strong `ETag` values are pinned with `If-Match`; any `ETag` change/addition/removal or object length (`Content-Range` total size) change fails explicitly.
  - Because Bilibili slice-cached CDNs frequently omit `ETag` and return per-slice cache timestamps in `Last-Modified`, `Last-Modified` changes alone do not abort range reads and `If-Unmodified-Since` is not sent.
  - Validator errors report only field names, ETag class, byte range, and request/download counts — never raw validators or signed URLs.
  - Missing Range support or exhausted budgets fail explicitly with no over-budget download fallback. Tracks without an efficient index may scan most or all of the file within budget while uploading only the target slice.
- **Sample cropping and short-tail verification**: Media PTS are normalized to the 16 kHz sample clock and cropped by sample count; output must match the exact requested PCM/WAV length. If decoding ends early, the plugin inspects the container and runs `ffprobe` to verify the selected track's declared endpoint via either a non-fragmented sample table or a complete flat DASH `sidx` (identifying the selected track, covering whole fragments from the first `moof` through exact file EOF within budget; hierarchical/multiple/prefix-only indexes and trailing data are unsupported). Only a verified reached endpoint allows filling the tail with silence; full-length slices skip `ffprobe`. Returned ASR timestamps are validated against the slice and mapped back to original video time without rewriting video duration or targets.
- **Memory and deployment caveats**: Cancellation, decode errors, and budget failures never upload partial WAVs. `ffmpeg` and `ffprobe` RSS sit outside `kaguya`'s Go body budget (thread/worker caps are not a hard memory cap), so ensure sufficient host RAM. Real CDN index compatibility, Cloudflare WAV decoding, and App end-to-end behavior require deployment validation.

### Error handling and diagnostics

- **Never triggers ASR**: HTTP `412`/`429`, verification responses, invalid subtitle metadata, and subtitle download errors. Audio metadata queries obey the instance's Bilibili API cooldown and cannot bypass login, payment, or risk-control checks.
- **Never cached as "no ads"**: Full-text-only responses, missing/invalid timestamps, Cloudflare `success:false`, and empty speech results.
- **Cache isolation**: Includes the ASR provider, URL, credentials, model, configured language, and size limit.
- **Stages and reasons**: Tasks expose `audio_metadata`, `audio_download`, and `transcription` stages (provider and model appear immediately once audio fallback starts). Reason codes include `asr_auth` (authentication failure), `audio_too_large` (read or WAV size limit exceeded), and `asr_no_speech` (no speech detected). Errors never leak keys, audio, or signed URLs.

## Domain and protocol matching

- **Captured domains (TCP 80/443)**: `grpc.biliapi.net`, `app.bilibili.com`, `api.bilibili.com`, and `www.bilibili.com`.
- **Priority-blocked fallback API domains**: Matching the upstream sgmodule, an enabled instance blocks `api.biliapi.com`, `app.biliapi.com`, `api.biliapi.net`, and `app.biliapi.net` with priority using `kaguya`'s `block` action (without emulating Surge's DNS No Record or TCP RST) so the App cannot bypass MITM. Disabling the instance removes these rules on reload.
- **DNS requirement**: Kernel domain matching relies on regular DNS domain-to-IP mappings; unmapped connections stay on eBPF direct (the plugin does not intercept all TCP/443 traffic just to inspect SNI/Host). If traffic is missed, verify the client resolves these domains through `kaguya` rather than encrypted DNS, HTTPDNS, or a stale cache.
- **gRPC framing**: Accepts uncompressed and `gzip` frames (including `gzip` without `Grpc-Encoding`). Explicitly unsupported encodings, corrupt frames, and over-limit bodies pass through unchanged. Zero recorded tasks can also mean unsupported paths, Content-Type headers, or frame formats rather than missed domain matching.

## Recognition and skipping policy

### Short videos (< 120 seconds)

Parts shorter than **120 seconds** are skipped; parts of 120 seconds or longer are processed normally (matching the [upstream browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js)).

- Skips cloud queries, subtitle/audio downloads, ASR/LLM calls, short-table rewrites, and skip cues. If discovered after metadata lookup, processing stops immediately.
- Recorded as `skipped` with reason `short_video` (saved locally, never treated as "no ads" or uploaded to the cloud).
- Re-checked before each ASR upload, context segment, and LLM round (already-admitted calls cannot be undone). If duration later updates to `>= 120s`, unfinished demand resumes once without waiting for expiry (even before terminal publication); repeated flips require fresh danmaku demand. Interrupted preparation never becomes an empty success.

### Whole-video subtitles vs. 6-minute ASR blocks

- **Complete subtitles**: One LLM call recognizes the entire current part; subsequent danmaku intervals do not call the model again.
- **On-demand ASR (no subtitles)**: Scheduled in fixed **6-minute blocks**. The first valid danmaku request authorizes the current block, and the first successful response in that block authorizes the next block. Seeking mid-video targets the requested block directly without backfilling skipped blocks.
- **Demand gating**: Playback and subtitle metadata alone create no paid demand (task stays in `awaiting_danmaku`); a new subtitle URL can resume an existing demand that failed on subtitles. `recognition_window: {start_ms, end_ms}` records the current attempt's whole-video or single-block target, not the model's context range.
- **Context layout and evidence**: Complete subtitles pass title, duration, and full text at once. ASR appends each acquired slice and its `coverage` as a separate message in acquisition order (neither backfilled context nor seeks reorder or rewrite old slices), placed before the final trusted task message (previous task messages and model answers are omitted). Ads require evidence within acquired coverage: boundaries may extend past the target if covered, but must never be guessed across unknown gaps or truncated at the target edge. Silent subtitle pauses are not untranscribed gaps; text alone still cannot substitute for visual cues.

### Bounded context expansion (`need_context`)

On the ASR path, the model may return `need_context: "before"` or `"after"` (with `ads: []`) only when missing adjacent context prevents judging or finding full boundaries of a suspected ad inside the current target. Once resolved, it returns complete ads with `need_context: null`.

- **Direct trigger**: Triggers transcription of the adjacent **6-minute block** directly without new danmaku authorization (context-request rounds are never published as results).
- **Hard caps**: At most **2 block extensions** and **3 LLM calls** per task (both extensions may go in the same direction; the third round removes the context option). Candidate blocks are always the **2 blocks on each side** of the original target, chosen nearest incomplete block first. Already-cached blocks are included in the input and skipped without retranscription. A selected block transcribes only missing gaps (preserving edge overlap; scattered gaps may take multiple ASR requests).
- **Target preservation**: Added context does not expand the recognition target or mark added blocks as recognized. For example, if target `0:00–6:00` contains an ad at `5:00–7:00`, expanding `6:00–12:00` yields the complete `5:00–7:00` ad for the original target; when the client later reaches `6:00–12:00`, that block reuses the cached transcription and runs its own recognition.
- **Retries and exhaustion**: Retries reset the per-attempt call count without moving the candidate boundary past the original 2-per-side limit (up to 4 surrounding blocks total across retries; cache expiry can re-trigger ASR). If more context is needed with no allowed blocks left, the task fails with `context_budget_exhausted` (never published as empty success or retried indefinitely). Complete subtitles never request extra audio.

### Classification prompt, product metadata, and provider input caching

- **Classification rules**: Follows the [upstream prompt](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/prompt.txt) — evaluates promotional cues in context, excludes single-brand/product reviews, separates sponsor acknowledgments from substantive ads, instructs the model to ignore complete ads under 10 seconds (excluding incomplete edge fragments), and estimates intra-line boundaries by character-position fraction (model instructions, not deterministic post-filters). Handles non-Chinese content in the same call without separate translation.
- **Product metadata**: Returns concise Chinese `product_name` and `ad_content` in the same call. Missing or malformed text never invalidates a valid interval; fields are cleaned, whitespace-folded, and capped at **160 characters** (overlapping intervals merge and deduplicate text). Legacy records without these fields remain usable with no extra LLM call. Status messages are derived locally (`msg` from the model is not required).
- **Provider prefix caching**: Keeping earlier slice messages stable lets providers reuse input caches up to the previous transcription and compute only new slices plus the task suffix. Cache hits and discounts depend entirely on the provider, model, routing, and retention policy and are never guaranteed. Real data updates are never frozen to chase cache hits, and no unverified cache-control parameters are sent. See [logs and status](#logs-and-status) for reported cached-token stats.

### Partial vs. whole-video results

- **Partial (`partial`)**: Keeps at most the current and next block in memory (each with independent expiry; hits and block shifts do not extend TTL; no whole-video coverage ledger). Valid current-block ads continue delivering while the next block scans. `ready_windows` lists completed unexpired blocks. Partial ads offer manual-only skipping (`manual_partial`), are never saved to `cache_file` or uploaded to the cloud, and an empty partial result never implies the whole video has no ads.
- **Whole-video success**: Requires complete input whose single target covers the entire video (complete native subtitles, or a fully transcribed video of at most one block). Multi-block ASR is never stitched into whole-video success; seeking back to an evicted block may call the model again.
- **Duration growth after ASR**: If later metadata reveals the part is longer than a completed ASR target, only the recognized prefix stays usable; the suffix requires on-demand recognition. New disk and cloud ASR records store `asr_end_ms` (older records without it keep their prior semantics).

### Duration validation and the 80% ad-fraction threshold

- **Duration priority**: Current CID playback duration from `PlayView` / `PlayViewUnite` -> `View` part info -> local cache (multi-part videos always use only the current part). For cloud results without `asr_end_ms` that contain ads but no duration, the plugin queries Bilibili video info once more; on failure, risk control, or timeout, intervals stay deliverable as manual `疑似广告片段，点击跳过` without assuming a low ad fraction. Later App metadata updates the decision without re-recognition.
- **Strict range checks**: Ad intervals must fit inside the known duration of the current part — out-of-range intervals are rejected rather than truncated. Invalid cloud records fall back to local recognition, invalid disk entries are ignored, and model outputs revalidate against the latest duration before publication.
  - If shorter metadata arrives *after* completion and makes existing intervals out of range, the result is retained for diagnostics while delivery pauses (neither saved nor uploaded, nor treated as no-ad).
  - Revoking a shared result invalidates all generations; even longer later metadata does not revive a revoked record (subsequent requests re-query or re-recognize).
  - Example: `[290, 600]` in a 300-second video is rejected; in a 720-second video it jumps cleanly across danmaku segments to 600 seconds without truncating to the current interval end.
  - While duration is unknown, valid intervals offer manual skipping only.
- **Recoverable duration failures**: If a task failed *only* because the known duration was too short for otherwise valid intervals, a later valid duration (long enough for all intervals, or confirming a short video) clears that negative cache immediately without waiting for backoff (still subject to queue capacity and API cooldown). Bad intervals, model/ASR errors, auth failures, and rate limits do not qualify.
- **80% ad-fraction rule**: Effective ad fraction = total merged ad duration / current part duration (overlaps are not double-counted). At **80% or higher**, all newly delivered legacy cues switch to manual `该视频可能为广告视频，点击跳过` (clicking jumps to each interval's end, preserving normal content between ads). Below 80%, automatic skipping applies. This applies identically to local, cloud, and disk results; `partial` results remain manual-only.
- **Disk cache duration lookup**: `cache_file` stores known duration alongside whole-video intervals. If a valid cached entry lacks only duration, manual cues are served immediately and one background duration lookup is queued (no re-recognition, no segment-table rewrite; failed lookups do not retry during that activation; later App duration updates without extending TTL). Legacy entries without `completed_at` skip this lookup.
- **Commit boundary**: Full-result TTL is checked on consumption (even without `cache_file`). All rules apply before the response commit boundary; committed responses and cues already in the App cache cannot be revoked. See [automatic and manual skipping](#automatic-and-manual-skipping) for client behavior.

## How danmaku loads when the model is slow

### Default asynchronous flow (`wait_timeout: 0s`)

By default, danmaku responses do not block waiting for the LLM:

1. Mobile `PlayView` / `PlayViewUnite` requests supply the AID/CID, and their responses supply the current part's duration. Only the first valid danmaku request triggers recognition; the same video under the same client and credentials shares one task.
2. Upstream danmaku returns normally without waiting for the model. The first rewritable segment table waits up to `cloud_timeout` for a cloud hit; on a miss while recognition is running, legacy `pull_mode=1/2` responses subdivide the initial timeline as described in [short danmaku intervals](#short-danmaku-windows). Background work uses the host's runtime HTTP client, follows `kaguya` routing, and enforces per-stage budgets.
3. Once complete or partial recognition finishes, subsequent responses receive cues (partial results remain manual-only). If an ad's original cue was already missed, a later overlapping interval can receive one manual catch-up cue targeting the real ad end. Original danmaku and unknown protobuf fields stay intact.

### ASR block scheduling and failure isolation

- **Block authorization**: ASR blocks differ from danmaku transfer intervals — a successful `[0s, 15s)` response already authorizes the next 6-minute block `[360s, 720s)` without waiting for `[120s, 360s)`, and other requests inside the same block do not re-trigger it.
- **Single-flight demand**: Each key keeps at most one running task and one latest current-plus-next-block demand. The single-block target freezes before audio is fetched; current block completes before next block starts. Seeking replaces the latest demand without backfilling skipped blocks. Client prefetching can still incur ASR/LLM cost, and queueing, cold-start ASR, model latency, or seeking can still deliver results after the next interval returns.
- **Per-block failure isolation**:
  - A model output error in one block does not block other blocks; each retained block tracks non-retryable failures separately (preventing ping-pong retries).
  - Background workers only process authorized unattempted blocks; expired results require fresh danmaku demand (no cyclic background rescanning).
  - A refresh request on an expired block stays authorized while another block is running unless a newer seek supersedes it.
  - Recoverable duration failures stay attached to their block. Retryable cooldowns (rate limits, timeouts) apply across blocks and cannot be bypassed by seeking.
  - A next-block failure never revokes confirmed, unexpired current-block ads, and a late old response never overrides a newer seek.

### Cue timing, catch-up, and deduplication

**Danmaku segments already returned to the client cannot be rewritten later.** Because clients preload segments, first playback can miss early or all ads. The plugin tracks observed responses and logs missed/catch-up opportunities in `kaguya` logs and `status` (there is no in-App push channel or browser `<video>` control).

- **Original trigger time**: `start + min(2, (end - start) / 2)` seconds (integer milliseconds, independent of response interval). Intervals ending before that trigger do not pull it earlier; the containing interval supplies it.
- **Catch-up cues**: Start at the later interval boundary and are always **manual-only**, because the server cannot tell delayed recognition apart from an intentional seek.
  - Example: For an ad at `05:00–07:00`, the stable original cue is at `05:02`. If the first 6-minute segment returned early, the next segment receives a manual cue at `06:00` targeting `07:00`. An ad ending at `06:00` gets no jump action in the second segment, though its description danmaku belongs there.
- **Per-ad deduplication**: Scoped to client/Cookie/video context. Returning any usable cue suppresses later catch-up cues (including retries and out-of-order requests), while intervals containing the stable original trigger may still return that original cue. Failed or canceled delivery does not consume the opportunity. Concurrent requests serialize selection and recording after reading upstream bodies.
- **Delivery tracking and provisional rewrites**: Recorded once a valid `DmSegMobile` response is ready to pass downstream (not a client cache or playback receipt). Failures, cancellations, undecodable bodies, and gRPC errors do not advance tracking; disabled-danmaku responses are marked separately. Records are isolated by source/Cookie/video and legacy vs. chapter delivery, stored in memory only, expire after **10 minutes** without a valid response, and clear on reload or eviction. Legacy rewrites (including notice-only and partition-only changes) remain provisional until the upstream body closes — if state changed, original wire bytes and headers are restored and rolled-back cues are not counted.

### `pull_mode=0` waiting (`wait_timeout`)

`pull_mode` is selected by the client on `DmSegMobile` (request parameters are left unchanged). `pull_mode=0` (or omitted) fetches traditional fixed 6-minute segments by index and does not use short segment tables.

- Setting a finite `wait_timeout` (e.g. `20s`) lets `pull_mode=0` responses wait for the current complete or partial task.
- The budget starts when the request enters the plugin and includes upstream time. Ready results return immediately; failure or timeout falls back to normal danmaku. Client timeouts still apply.
- Waiting delays only that danmaku response (never video media or other requests). Canceling an HTTP request ends only that wait — the shared background task continues within its own per-stage budgets.

### Subtitle metadata observation and reuse

Mobile `DmView` and web `/x/player/wbi/v2` or `/x/player/v2` responses are observed passively to cache subtitle URLs for later danmaku demand without starting an LLM call or blocking the response.

- **Track selection priority**: Skip unsupported URLs -> prefer non-machine-translated -> prefer original language -> prefer CC subtitles within the same language -> keep server order. Machine-translated tracks are still used if they are the only option.
- **Validation**: Web observations require matching CID, matching AID/BVID if present, valid API `code`, and no `v_voucher` (background queries apply the same ID checks).
- **Resumption and URL refresh**:
  - Later subtitle URLs feed queued tasks and can immediately resume a block whose anonymous web subtitle query failed.
  - After a subtitle download fails, a *different* valid URL (e.g., refreshed signature) resumes immediately. A new URL arriving mid-download resumes at most once within the same subtitle-preparation budget; a still-newer URL arriving before failure publication allows one completion-time handoff per externally authorized attempt (further churn waits for renewed danmaku demand; failed queue admission does not consume the handoff).
  - A successfully fetched empty native track is remembered alongside valid ASR input so model retries do not refetch that same URL (a different URL still attempts a native-subtitle upgrade).
  - The same failed URL never triggers an immediate retry, and new URLs never rerun successful or model-failed tasks. After a subtitle CDN `401`/`403` and backoff, renewed demand re-queries subtitle metadata rather than reusing the rejected URL (a different App-observed URL remains usable).

## Short danmaku windows

> **Scope**: Applies to legacy airborne delivery, and to iOS 9.17.0+ chapter clients while recognition is still pending and chapters have not yet been returned via `ViewProgress` (so late async results can still show plain-text ad reminder danmaku). Once chapters have been returned, upstream danmaku and segment tables remain untouched and bypass the synthesized cache.

While recognition is pending on legacy `pull_mode=1/2` requests, the plugin automatically inserts **15-second** boundaries across the first **2 minutes (120 seconds)** of the first-packet segment table:

- **Fixed parameters**: Step is `15s` (`danmaku_window_ms: 15000`), prefix is `120s` (`danmaku_prefix_ms: 120000`), independent of `task_timeout` (no separate toggle).
- **Table rewriting**: Example — `0, 120, 360 s` becomes `0, 15, 30 ... 120, 360 s`. All original boundaries are kept, original intervals under 15 seconds are never enlarged, and boundaries never extend past the table end.
- **When kept unchanged**: Whole-video cache hits, completed/failed tasks (including complete "no ads"), unknown modes/rules, out-of-range boundaries, disabled danmaku, corrupt elements, or insufficient body memory. While the next ASR block is still running, the current block may keep subdividing without affecting manual cues for already-confirmed ads.
- **Bounded cloud wait**: Before committing the first response, the cloud query gets one wait bounded by `cloud_timeout` (starting on plugin entry, including upstream and queueing). On a hit, the original table is used; on a miss, failure, or timeout, state is rechecked and subdivision applies only if the task is still queued or running (no model wait).
- **Protocol handling**: Upstream requests stay unchanged. `pull_mode=1/2` uses segment index when `pe=0` (`ps` may be `0` or an iOS playback-position hint). The rewritten first response includes the full table of subsequent boundaries and keeps only danmaku within the first interval. Subsequent explicit millisecond `ps/pe` requests (where upstream usually returns no rules) use the requested interval and keep full danmaku.

### Synthesized segment cache and operational caveats

- **Local trimming cache**: When the first response is shortened, the original pre-rewrite danmaku stay in memory so later explicit-interval requests falling inside that data (e.g. `15–30` and `30–45` within a `0–120 s` original response) are trimmed and served locally with current airborne cues, while `120–360 s` still queries Bilibili.
- **Isolation and limits**: Isolated by client, Cookie, login metadata, request options, and target endpoint; in-memory only; capped at **16 MiB** per instance (counts toward host body budget), entry count follows `cache_entries`, fixed **10-minute** TTL (not extended by hits; expired entries cleaned on access). Released on stop or reload; cache misses or low memory fall back to Bilibili.
- **Operational notes**:
  - Already-sent timetables continue to be honored, and the next indexed request uses the original table once recognition finishes.
  - Segment ranges measure video time while task budgets measure wall time — queueing, playback speed, seeking, or client preloading can still outrun recognition.
  - Code updates require rebuilding and restarting `kaguya`; config-only updates use `kaguya reload` plus reopening the video. Clients must respect the first-response segment table.
- **Coverage stats**: `returned_segments` lists fully covered 6-minute segments (`returned=1–2`); partial coverage prints actual time ranges (e.g. `01:00–01:15`). JSON uses milliseconds in `returned_ranges` and seconds in `contiguous_through` / `furthest_through`. Up to **1024** disjoint intervals are tracked; beyond that, `coverage_incomplete` is set and unconfirmed ads show `coverage_unknown`.

## Bilibili API returns 412

`Failed while fetching video info: HTTP status 412` means Bilibili rejected the plugin's extra background web video-info request. It does **not** mean MITM failed to intercept playback traffic, nor does HTTP `412` alone distinguish between Cookie, egress IP, or risk-control causes.

### Reusing client-observed metadata

To avoid unnecessary `/x/web-interface/view` calls, local recognition prefers metadata the client already received:

- **Playback duration**: Current CID duration from `PlayView` / `PlayViewUnite` responses (milliseconds converted to seconds).
- **Part metadata**: Video title and per-CID part durations from `View` responses. A whole-second `View` duration does not override a more precise playback duration within the same second, though a different second can correct it. Total video duration never replaces the current part's duration.
- **Subtitle URLs**: Valid URLs from `DmView` or web player responses (canonical BVID and numeric AID match the same video; CID and client/Cookie context must still match).

Once a reliable duration is known, `/x/web-interface/view` is skipped (a missing title can attach later). Web video info is requested only when a reliable duration is absent, and is reused within the same task.

Observed playback metadata is isolated by source, Cookie, and AID/CID in bounded memory for at most `min(10m, cache_ttl)`. Observing `View` never enqueues all parts; late valid playback metadata resumes tasks previously blocked by a video-info error without retrying the rejected API.

### Serial API gate and cooldown

- Extra video, subtitle, and audio info API requests from the same instance run **serially**.
- HTTP `412`/`429`, Bilibili API `code=-412/-352/-509`, or HTTP `200` with `code=0` containing `data.v_voucher` (the voucher value is never logged) trigger an instance-wide cooldown for `retry_after`.
- Other videos do not pile on requests or extend the cooldown, and there is no timed background retry. Cloud cache, subtitle/audio CDNs, ASR, LLM, and the client's own requests are unaffected — tasks with playback metadata and subtitles proceed normally.
- **Diagnostics**: `Bilibili API:` in `status` (and `bilibili_api` in JSON) shows actual requests, playback metadata reuses, rejections, cooldown-skipped requests, and cooldown expiry. Skipped tasks show `Waiting before ...` and do not increment `failed_attempts`; `metadata_source=playback/web_api` shows which source was used.
- **Troubleshooting persistent 412s**: Check the `outbound` logged for `domain=api.bilibili.com event=download_dial` during the same window. Background queries follow `kaguya` runtime download routing and may exit through a different outbound than the App. Confirm that egress can reach Bilibili normally, then wait for cooldown or supply metadata via a new playback request.

## API cloud cache

The cloud cache speaks the Cloudflare D1 protocol used by the upstream [browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js#L290) and [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js).

```text
bilijump {
  # Keep existing LLM settings (api_url, model, etc.).
  cloud_cache: true       # Enabled by default; set to false to disable all cloud calls.
  cloud_writeback: false  # Opt-in; uploads validated complete local results.
  cloud_timeout: 3s       # > 0s and <= 30s; separate budget per query and per writeback.
}
```

- **Endpoint and token**: `cloud_api_url` defaults to the upstream [shared D1 query endpoint](https://api.cloudflare.com/client/v4/accounts/34c49ed8e1d2bd41c330fb65de4c5890/d1/database/c1ad567a-2375-49b4-83e2-d1de52a0902f/query) with the browser extension's public client token. Override with `cloud_api_key` or `cloud_api_key_env` (mutually exclusive). The built-in token is sent **only** when `cloud_api_url` exactly matches the default URL — custom endpoints require explicit keys (or omit auth if open). Cloud tokens are never mixed with LLM keys or Bilibili Cookies.
- **Switches**: `cloud_cache: false` disables all cloud operations; enabling `cloud_writeback` requires `cloud_cache: true`.

### Lookup order and D1 schema

Processing order is **local cache -> cloud query by CID -> subtitles or optional ASR -> LLM recognition -> optional writeback**:

- **Query SQL**: `SELECT data,model,title FROM bilijump WHERE cid = ? LIMIT 1`, reading JSON from `result[0].results[0].data` (timestamps accept numbers or numeric strings).
- **Cloud hit**: Needs no subtitle or LLM config and preserves the record's model source; empty `ads: []` is a valid hit. Records carrying `asr_end_ms` require a known current duration within recorded coverage even for empty ad lists (otherwise treated as a miss). Other records with ads still allow manual skipping if duration lookup fails. See [recognition and skipping policy](#recognition-and-skipping-policy).
- **Writeback eligibility**: Uploads only validated complete local results (including whole-video "no ads"). Never uploads `partial` results, missing-subtitle skips, Cookie failures, recognition errors, or cloud hits.
- **Writeback SQL columns (9)**: `aid,bid,cid,data,subtitle,title,type,model,tokens`. On CID conflict, updates only `data,subtitle`.
  - `data`: `ads` (original-video seconds, `product_name`, `ad_content` or empty strings) and a nonempty `msg`.
  - `subtitle`: always empty; `type`: `字幕` or `音频`; `tokens`: actual model token usage or `null`.
  - Subtitle text, Cookies, LLM keys, and client IPs are never uploaded.
- **Execution and fallback**: Queries and writebacks use the runtime HTTP client, follow `kaguya` routing, and disable redirects. Writeback runs after local result publication (never blocks danmaku) on the same worker before taking the next task; reload/stop cancels and waits for it. Writeback failures preserve the local result and are tracked separately. Query failures or invalid records fall back to local LLM recognition if configured; without a model, a cloud miss enters `retry_wait`.

### Scope, waiting, and status reporting

- **Sharing scope**: Upstream records are keyed per CID (not partitioned by model, Cookie, or client) with no cloud TTL; locally, `cache_ttl` governs how long hits stay cached before re-querying. Changing cloud URL, credentials, or toggle switches the local cache context without wiping unrelated entries.
- **Wait behavior**: For `pull_mode=1/2`, the first packet (`pe=0`) waits up to `cloud_timeout` (explicit-interval requests do not wait); for `pull_mode=0`, `wait_timeout > 0` governs the full wait, and when `wait_timeout` is `0s` the response still waits up to `cloud_timeout` for an in-flight cloud lookup without waiting for a model. For iOS 9.17.0+ chapter delivery, `ViewProgress` waits up to `cloud_timeout` for an in-flight cloud lookup (or runs a bounded read-only cloud lookup if none is running yet) without starting ASR/LLM or fetching Bilibili metadata.
- **Status fields**: `success/cloud` marks cloud hits; `--json` adds `source`, `model`, `cloud_write` (`pending`/`saved`/`failed`/`canceled`), and `cloud_error`. If latest duration invalidates a result or marks it a short video before upload, writeback records `invalid_result` / `short_video` and skips upload (not counted as an HTTP write error). The `Cloud:` line tracks hits, misses, query failures, and pending/saved/failed writebacks (or `Cloud: disabled (local recognition only)`). Cloud errors are separate from recognition failure counts; counters reset on rebuild and persist on reuse.

## Automatic and manual skipping

### iOS 9.17.0+ native chapters

[Sparkle documents mandatory Chronos RSA verification starting in Bilibili App 9.17.0](https://github.com/kokoryh/Sparkle/blob/d513a2eeab382c640ccd5d6ecd76e07c4828b1ed/src/script/bilibili/README.md).

- **Client detection**: Unambiguous `bili-universal/<decimal build>` User-Agents with build **`>= 91700000`** (including 9.18.0) use native manual chapters and preserve official Chronos and its signature even if the MD5 matches a legacy map. Missing, malformed, or conflicting client IDs authorize neither resource replacement nor chapter rewriting. Recognized `bili-hd`, `bili-hd2`, and `bili-inter` editions retain exact-hash legacy behavior without applying the universal build cutoff.
- **Delivery**: Both `ViewProgress` reply schemas receive native type-2 chapter intervals from existing valid results in the same client/Cookie/video context (including complete ads from `partial` results while a later block runs). Requires a known valid duration; expired, revoked, out-of-range, or short-video results are never delivered. When `cloud_cache` is enabled, `ViewProgress` awaits an in-flight cloud lookup (or performs a bounded read-only cloud lookup when no task is queued yet) within `cloud_timeout` so shared cache hits apply on the first play. `ViewProgress` never starts ASR/LLM, never fetches missing Bilibili duration, and has no model wait or push refresh — if a local model finishes after `ViewProgress`, subsequent `DmSegMobile` intervals receive a plain-text top-fixed reminder danmaku (`疑似广告 MM:SS–MM:SS：产品名 — 摘要`, with no `airborne` action) while reopening the video delivers full native chapters.
- **Labels and usage**:
  - Ad chapters: `疑似广告：产品名 — 摘要` (capped at 160 runes; falls back to `疑似广告`).
  - Non-ad gaps: neutral `视频片段` (does not imply ad-free coverage).
  - Existing native chapter boundaries, titles, covers, and unknown metadata outside ad portions are preserved.
  - Selecting an ad chapter jumps to its start — **select the following content chapter to skip the ad** (no automatic seek and no synthetic chapter after a terminal ad).
- **Rounding and limits**: Integer seconds — starts round down, ends round up, clamped to whole-second video duration (each edge may expand by `< 1s`). Native chapters, ads, and final partitions are each capped at **128 entries**, and the encoded response must stay within **4 MiB**. Invalid/ambiguous chapters, overflow, cancellation, or insufficient body budget preserve the original response without stripping metadata or Chronos.
- **Commit boundary and diagnostics**: Result validity and request ownership are rechecked after closing the upstream body; failed checks restore the original compressed wire bytes and headers (committed output cannot be recalled). Legacy and modern clients share recognition under the same key while keeping independent `danmaku` and `chapters` observations: `chapters.chapter_only` marks modern delivery, `chapters.chapters_returned_at` records accepted chapter responses (independently of `last_response_at` and ordinary danmaku coverage), and chapter delivery does not increment `injected`/`cues_added` or emit legacy late-cue warnings.

### Legacy airborne delivery

Inspects Chronos descriptors in `bilibili.app.view.v1.View/ViewProgress` and `bilibili.app.viewunite.v1.View/ViewProgress`. Only recognized legacy clients with explicitly mapped resource MD5s have `md5` and `file` replaced and `sign` stripped; the client then downloads the modified Chronos script (no sgmodule needed, and `kaguya` never executes JavaScript). Unknown versions keep the original response untouched.

#### Cue modes and text

| Mode | Condition | Danmaku text | Behavior |
| --- | --- | --- | --- |
| Automatic | Complete result, ad fraction `< 80%`, original trigger | `空指部已就位` | Top-fixed (`mode=5`, font size 50), `airborne` action; pinned Chronos auto-skips on this exact marker |
| Manual (high ad fraction) | Complete result, ad fraction `>= 80%` | `该视频可能为广告视频，点击跳过` | Click to jump to ad end; no automatic skip |
| Manual (fallback / partial / catch-up) | `manual_partial`, unknown duration, or catch-up cue | `疑似广告片段，点击跳过` | Click to jump to ad end; no automatic skip |

- **Undo behavior**: Pinned universal, HD, and international Chronos scripts implement undo by seeking just past the cue time rather than tracking canceled ads. Different ads, manual replay before the original trigger, or already-cached instructions can still trigger jumps; there is no server-side undo acknowledgment.
- **Ad description danmaku**: When `product_name` or `ad_content` is available, a separate scrolling danmaku (`mode=1`, font size 25) shows `广告内容：产品名 — 摘要` (capped at **160 characters** with an ellipsis; either field alone suffices; no placeholder when absent) at the ad's integer-millisecond end. It uses a stable ID in its own namespace, carries no `airborne` action or command attributes, is idempotent on reprocessing, and does not increment `injected`/`cues_added` or continuation counts. It covers all valid ads (including partial) in the half-open interval containing the ad end (even if the ad ends exactly at the interval's start), may appear during normal playback (not a skip ack), and is dropped first if a combined rewrite exceeds body budget.
- **Chronos version mapping**: Follows [Sparkle](https://github.com/kokoryh/Sparkle/blob/a4e25fb8befb8e91d20b131e92b5396507fc6b7a/src/script/bilibili/protobuf/handler.ts#L158) pinned to [Chronos commit 69a8996](https://github.com/kokoryh/chronos/tree/69a8996b1f1311b606021e3f194b0390280ab618). Already-patched hashes are recognized; User-Agent editions never select replacements for unknown MD5s.
- **Unknown MD5 handling**: Not a recognition error — the original resource stays intact and logs `selection=unknown_version compatibility=unverified` with `original_md5` (no URL or signature). Up to **64** normalized unknown MD5s are tracked per instance (first encounter logs **warn**, repeats log **debug**, preserved across unchanged reloads). Malformed/duplicate fields, unsupported encodings, and error responses pass through unchanged.
- **Client prerequisites**: The client must be able to reach `raw.githubusercontent.com` through `kaguya` routing to download Chronos. `Bilijump: Chronos resource updated for automatic skipping` confirms only the response rewrite. After updating and restarting `kaguya`, reopen the video (or fully restart the App) to trigger `ViewProgress`. Actual skipping still requires compatible App versions, timely resource loading, and danmaku arriving before the trigger point.

## Cookies and recognition limits

### Capture, isolation, and allowlist

- **Captured traffic**: Request Cookies passing through MITM on `api.bilibili.com`, `app.bilibili.com`, `www.bilibili.com`, and `grpc.biliapi.net`.
- **Source isolation and TTL**: Isolated by client source IP seen by `kaguya` (IPv4 and IPv6 cached separately; up to **256 sources**; expires **1 hour** after the last capture of a nonempty `SESSDATA`). Cache hits, disk restores, and device-only Cookies do not extend validity; IP changes require recapture. Shared-IP users cannot be separated — for a fixed account, set `capture_cookie: false`, configure explicit credentials, and restrict `mitm` client scope.
- **Allowlisted fields (6 only)**: `SESSDATA`, `bili_jct`, `DedeUserID`, `DedeUserID__ckMd5`, `buvid3`, and `buvid4`. Sent exclusively to fixed Bilibili APIs — never to subtitle/audio CDNs, the LLM, or ASR providers. The runtime client uses no `Cookie jar` and does not follow redirects.

### Persistence (`persist_cookie`)

`persist_cookie` defaults to `true` and stores captured logins via `plugin.RuntimeServices.Storage`:

- **Storage path**: `/var/lib/kaguya/plugins/state/bilijump/cookies.json` for the default instance, or `/var/lib/kaguya/plugins/state/bilijump@personal/cookies.json` for an instance named `personal`. `KAGUYA_LOCATION_CACHE` replaces `/var/lib/kaguya`; special names are URL-path-escaped (including `@`). Adding or removing other instances does not change existing paths.
- **Format**: Unencrypted versioned JSON containing source IPs, allowlisted Cookies, and last capture time (file mode `0600`, new directories `0700`). Never writes explicit `cookie`/`cookie_env`, unknown-source Cookies, or statistics.
- **Lifecycle and maintenance**: Independent **1-second** coalesced background save path (separate from the result cache); deletes the file on final flush if empty. Disk restore runs once on first use of shared state; preparing a configuration neither reads disk nor mutates shared state.
- **Failure and shutdown behavior**: Runtime save failures retain the in-memory truth with a pending flag and keep retrying. Final save errors log a diagnostic without failing `kaguya` shutdown/reload. Corrupt, unreadable, or unknown-version files are ignored and overwritten on the next valid save (so a logout during failed restore is not undone). Shutdown waits for in-flight synchronous I/O with no hard deadline; abrupt exits or persistent disk errors can lose unsaved updates, including logouts.
- **Disabling**: `persist_cookie: false` keeps captures in instance memory only; `capture_cookie: false` disables both capture and disk restore (neither joins cross-generation persistent Cookie sharing or touches the file). Calling `Build` directly without `RuntimeServices.Storage` uses memory; without `RuntimeServices.SharedStates` disables cross-generation sharing. Delete the JSON file manually after disabling to wipe old state.

### Credential selection and invalidation

1. Nonempty `SESSDATA` in the current request
2. Login cache for the same source IP
3. Explicit `cookie` / `cookie_env`

- **Whole-set semantics**: Fields are selected as a unit without splicing accounts. Device-only fields (`buvid3`) neither overwrite nor shadow login credentials. An empty `SESSDATA`, empty `DedeUserID`, or mismatched `DedeUserID` clears the source's cache; adding an account ID when the cached login lacked one also requires a fresh login. A nonempty `SESSDATA` replaces the cache. Requests without a source IP apply only to that request. Queued tasks keep the credentials chosen at enqueue time.
- **Malformed or oversized headers (capture enabled)**: Unreadable or conflicting `SESSDATA`/`DedeUserID`, or either field in Cookie headers totaling **> 16 KiB**, selects **no credentials** for that request (including no configured fallback) and invalidates that source's cached login. Unrelated malformed tracking fields alone do not invalidate a login. With `capture_cookie: false`, request Cookies never affect explicit credentials.

### Status counters and MITM limitations

- **Status reporting**: The `Cookies` line reports capture state, explicit credential config, unexpired cache count, per-request selection counts (request/cache/config/missing), invalidations (expiry/account change/explicit clear), and persistence flags (`persistence`, `restored`, `pending`, `errors`). Shared-state diagnostics (restore/expiry/persistence errors) outlive instance rebuilds; selection and active invalidation counts belong to the instance (reset on rebuild, kept on reuse). No Cookie values or client IPs are output.
- **gRPC vs. web Cookies**: MITM can capture only Cookies carried on intercepted requests — mobile gRPC access tokens cannot serve as web `SESSDATA`. Observed App subtitle URLs download directly; otherwise configure `cookie_env` or visit Bilibili logged in from a browser on the same source IP. Without ASR, missing subtitles, expired logins, WBI signature changes, or rate limits preserve original danmaku and log the reason.
- **Interval guardrails**: Model intervals must be valid numbers within the current part's duration; overlaps merge, airborne cues inject only into overlapping intervals using the real CID without duplicating same-target actions, and catch-up remains available until a valid cue returns.

## Support scope and verification

- **Supported**: Regular video requests (`type=1`) to `bilibili.community.service.dm.v1.DM/DmSegMobile` on `grpc.biliapi.net` and `app.bilibili.com` (single-message gRPC, HTTP/gRPC `gzip`, preservation of unknown protobuf fields and trailers), native subtitles, [optional ASR](#audio-transcription-asr), and D1 cloud cache.
- **Passed through unchanged**: Nonzero `DmSegMobileReply.state` (disabled danmaku), ambiguous field encodings, unrecognized compression, corrupt frames, and over-limit messages.
- **Hard payload limits** (exceeding fails or passes through — never silently truncates):
  - Raw request snapshot: **64 KiB**
  - Raw response and decompressed message: **4 MiB**
  - Serialized video JSON input to LLM: **1 MiB**
- **Out of scope**: Web player skipping, HTTP/3 decryption, and non-skip sgmodule enhancements (such as homepage cleanup). When stacking multiple rewriting plugins on the same request, host configuration order applies; enable only one airborne injector.
- **Verification**: Offline tests cover async recognition, caching, cancellation, credential isolation, D1 read/write/fallback, Chronos version mapping, auto-skip markers, and gRPC rewriting without real accounts or paid models. End-to-end verification with real iOS/Android Apps is not yet complete.

## Logs and status

```sh
kaguya plugins status                               # Summary of all plugins
kaguya plugins bilijump status                      # Tasks, subtitle sources, and ad intervals
kaguya plugins bilijump status --instance personal  # Filter by instance ID
kaguya plugins bilijump status --json               # Full machine-readable report
```

Queries the daemon over local `/var/run/kaguya.sock` (no `api_port` required; never starts recognition tasks). `global.log_level: info` logs queueing, processing stages, results, and injection. Logs and status include BV/CID, title, model, and ad intervals — never client IPs, Cookies, API keys, subtitle text, or signed URLs.

The status header separates `Task:` (per-stage budgets excluding queueing), `Recognition:` (ad model), `ASR:` (provider/model or `disabled`), and `Danmaku window:` (`prefix` fixed at 2 minutes, independent of `task_timeout`).

### Table columns

| Column | Meaning |
| --- | --- |
| `STATE` | Current stage or outcome: `success/cloud` (cloud hit), `partial` (block complete), `skipped/short_video` (short video), `(#2)` (second attempt) |
| `SUBTITLES` | Source on one line: `bilibili` or the configured ASR provider, plus `(cached)` on transcript-cache hit; `not needed` on cloud hit; `-` when unknown (full transcription model appears in `ASR:`, details, and JSON) |
| `MODEL` | Requested or returned ad recognition model (`-` when unknown; cloud hits show the record's model) |
| `ADS` | Ad intervals on original video timeline: `none` (whole-video success, no ads), `none in target` (partial target only, not whole video), `-` (no result yet) |
| `ELAPSED` | Total task elapsed time (`Now:` in `Details:` shows the current step and its elapsed time) |
| `CONTEXTS` | Number of client/Cookie contexts when the same video has multiple |

Table rows merge by BV/CID (running first, then queued, otherwise most recent; missing titles fill from sibling contexts). Titles truncate to 48 columns and models to 32 columns in the table; details and JSON keep full values.

Key detail lines:

- `Details:` groups stages, playback policy, danmaku delivery, and errors per video/context, referencing repeated advice via `Action: [n]` -> `Actions:` at the bottom (IDs apply only to the current report).
- `Model tokens:` sums input, output, cached, and total tokens across this task's actual API calls (including context requests and truncated outputs). Fields missing from any round are omitted rather than guessed; genuine zeros stay visible; historical cache billing is never fabricated.
- `Cached transcript coverage:` lists still-valid acquired ranges from the input cache (distinct from completed recognition ranges).
- `Ad start–end: product — description` prints available product text (omits the separator if only one field is present; JSON exposes optional `segments[].product_name` and `segments[].ad_content`).
- `Danmaku:` reports `returned`, `contiguous`, `furthest`, `closed`, and per-ad delivery/catch-up status (`cue returned` and `best-effort cue returned` confirm response writes only, not client display or skipping).
- `Playback:` reports short-video skips, manual-skip policies, paused delivery for out-of-range intervals, and separate duration-lookup failures.

### Final states

| Final state | Meaning and handling |
| --- | --- |
| `awaiting_danmaku` | Playback/subtitle metadata observed, no danmaku demand yet; does not occupy a worker |
| `partial` | Current block complete; manual cues only, not whole-video completion; authorized next block can continue |
| `no_subtitle` | Access confirmed but no usable subtitles exist; normal skip, not counted as a failure |
| `missing_cookie` / `invalid_cookie` | Login credentials missing or rejected; supply or refresh Cookies as prompted |
| `retry_wait` | Retryable error (HTTP `412`/`429`, `5xx`, network error); after cooldown, requires a new matching request (no automatic retry) |
| `failed` | Non-retryable error (auth failure, invalid model output, etc.); check `Details:` for stage, reason, and advice |

With ASR enabled, unavailable subtitles trigger audio fallback first; the table shows the final outcome. An empty response without access evidence is never assumed to mean `no_subtitle`. `retry cooldown` indicates active backoff; `awaiting request` means ready for a new matching request. Cloud writeback errors report separately without invalidating local results.

### JSON output (`--json`)

Returns `{plugins, buffer_memory}` (where `buffer_memory` carries host process-wide buffer stats even with no active instances) using raw seconds without display rounding:

| Scope | Fields |
| --- | --- |
| Instance | `configured_model`, `task_timeout_ms`, `transcription: {enabled, provider, model}`, plus `cloud_cache`, `bilibili_api`, and `cookies` stats |
| `tasks[]` | Video IDs, title, `state`, `stage`, `reason`, `attempt`, timestamps, `source` (`model`/`cloud`/`cache`), `model`, `requested_model`, `segments` (with optional `product_name`, `ad_content`), `recognition_window: {start_ms, end_ms}` (whole video or 6-minute target clamped to duration, not context range), `ready_windows` (completed unexpired blocks) |
| Model usage | Optional `input_tokens`, `output_tokens`, `cached_tokens`, `total_tokens` in `usage` (summed across this task's calls; missing differs from `0`) |
| Skip policy | `duration` (seconds), `ad_fraction` (`0`–`1` for complete results), `skip_mode` (`automatic`, `manual_partial`, `manual_advertisement`, `manual_unknown_duration`, `short_video`, or `invalid_result`), `metadata_error` |
| Subtitle input | `transcript_source`, `transcription_model`, `transcript_cached: true` on hit, `transcript_windows` (`{start_time, end_time}` in seconds, no text), `metadata_source` (`playback`/`web_api`/`transcript_cache`/`local_cache`) |
| Danmaku delivery | Independent optional `danmaku` (legacy) and `chapters` (modern) objects (`chapters.chapter_only`, `chapters_returned_at`, `reminders_returned`; `last_response_at` omitted until an ordinary danmaku response returns). Both expose `returned_segments`, `returned_ranges`, `closed_segments`, `contiguous_through`, `furthest_through`, `last_response_at`, and `ads` (`awaiting_segment`, `late_partial`, `late_unrecoverable`, `cue_returned`, `continuation_returned`, `coverage_unknown`) |
| Short danmaku intervals | Legacy parameters: `danmaku_window_ms: 15000` (step) and `danmaku_prefix_ms: 120000` (prefix), independent of `task_timeout_ms`; see [short danmaku intervals](#short-danmaku-windows) |
| Multiple contexts | `tasks[].contexts[]` holds full snapshots per context (first matches the merged row; omitted when only one context exists) |

### Retention, counters, and log fields

- **Report retention**: Includes all queued/running videos plus up to **20** recently completed videos. `Current` counts task entries (`cached` = whole-video successes including empty lists; `partial`, `skipped`, and `awaiting_danmaku` counted separately). Disk hits show `cache` without original model or elapsed time.
- **Cumulative `totals`**: Accumulate from instance start (reset on config rebuild, kept on reuse): `started`/`succeeded`/`failed`/`retries`, `partial` (completed partial runs, not video count), `skipped`, plus separate subtitle and Cookie counters. Text displays `failed_attempts` and `cues_added` (JSON `injected`, not a client skip count). Cooldown-skipped requests and cache duration lookups do not increment attempts or failures.
- **Structured log fields**: `elapsed` (total task), `step_elapsed` (last step), `write_elapsed` (cloud writeback), `source=<model>` vs. `source=cloud model=<model>` (plus `requested_model` when the returned name differs), service, status code, `hint`, and retry time.

## Protocol references

Fields align with a pinned revision of the [Bilibili API archive](https://github.com/pskdje/bilibili-API-collect/tree/271b123a083698bf576101c21f534b3418768a43):

- [Danmaku (`dm.proto`)](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/community/service/dm/v1/dm.proto)
- [Web player (`player.md`)](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/docs/video/player.md)
- [Playback info (`playurl.proto`)](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playurl/v1/playurl.proto)
- [New playback info (`playerunite.proto`)](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playerunite/v1/playerunite.proto)
- [View (`view.proto`)](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/view/v1/view.proto)

The archive may lag current clients. Video IDs remain 64-bit, airborne extension fields follow the Surge script above, title/part observation covers legacy `View`, and `PlayViewUnite` supplies duration. Unknown Chronos versions pass through unchanged; see [automatic and manual skipping](#automatic-and-manual-skipping).
