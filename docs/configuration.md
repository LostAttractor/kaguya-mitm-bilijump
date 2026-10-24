# Bilijump Configuration and Operation

`bilijump` first queries shared ad intervals; on a miss, it passes Bilibili subtitles or audio transcriptions to an LLM to recognize embedded ads, then appends `airborne` actions to mobile danmaku responses.

The recognition flow follows the [Bilijump browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js), and the danmaku fields and actions follow the [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js) at the same revision. This plugin uses its own task queue, recognition prompt and local cache, and does not require loading the sgmodule.

The mobile metadata fields have also been checked against [bilireq's protobuf definitions](https://github.com/SK-415/bilireq/blob/4151478d2765eebe8d91280685b462bdab56e9ea/bilireq/grpc/protos/bilibili/community/service/dm/v1/dm.proto). These are community implementations of the client protocol and need re-verification as the Bilibili client changes.

## Configuration

First install and trust the certificate following `docs/zh/configuration/mitm-certificate.md` in the dae source, then merge the following into your configuration. API keys are provided through the dae **process environment**; when running as a system service, set them in the service environment, not only in an interactive terminal.

See [examples/dae.conf](../examples/dae.conf) for the full configuration, including model parameters, task budgets, cache and Cookie settings. The `bilijump` instance goes in the top-level `plugins {}`; `mitm {}` only manages the certificate and client switches. All `bilijump { ... }` snippets below go inside `plugins {}`.

`api_url` is the full Chat Completions URL; the plugin does not append a path. HTTPS services and self-configured local HTTP models are supported. Requests use `model`, `messages` and `stream: false`; the response is read from `choices[0].message.content`. `api_key` can replace `api_key_env`, and `cookie` can replace `cookie_env`; the same secret cannot be configured from both sources. Local models without authentication can omit the API key.

`task_timeout` defaults to `120s`; the maximum is 10 minutes. It starts when a worker begins executing the task and covers the cloud query, video info, subtitles, optional audio download/transcription and model calls, excluding queueing time. API requests inherit the task deadline, and a timeout cancels calls that have not finished; there is no separate LLM timeout. This setting also determines [the coverage of short danmaku segments](#short-danmaku-windows). `workers` is 1–16; `queue_size` is 1–1024; `cache_entries` is at least their sum and at most 8192. The cache TTL is at most 30 days; the failure retry interval is at least 1 second and no longer than the cache TTL. When the queue is full, the current danmaku is returned as usual, and later requests can try to enqueue again.

It is recommended to set `task_timeout` to an **integer multiple of 15 seconds**, such as `60s`, `120s` or `5m`, so that the end of the short-segment coverage range aligns with the fixed step. This is only a recommendation; other valid durations are still supported and are not rounded automatically.

`wait_timeout` defaults to `0s` and only controls how long traditional fixed-segment responses for `pull_mode=0` wait; it must be non-negative and no greater than `task_timeout`. For example, `wait_timeout: 20s` lets such a request wait for the shared recognition task; for details, see [danmaku loading](#how-danmaku-loads-when-the-model-is-slow). Short-segment and explicit-range requests for `pull_mode=1/2` do not use this wait budget.

`wait_timeout` and `task_timeout` are both business settings of `plugins.bilijump`. The host does not know about these two parameters; the Surge plugin's `script_timeout` and the sgmodule script `timeout` control the JS execution budget and are unrelated to the background recognition and response waiting here.

A relative `cache_file` is resolved against `DAE_LOCATION_CACHE`. The file is replaced atomically, has permissions `0600`, and stores only hashed keys, ad intervals, known durations, completion times and expiry times; it does not store Cookies, API keys or subtitles. Different instances should use different files; consistency is not guaranteed when different instances or processes share a file. After the model, endpoint, recognition prompt, client source or Cookie changes, results from the old context are not reused. Successful empty ad lists are cached too; failures, missing subtitles and credential problems are kept only in memory and must not be treated as "no ads". Without `cache_file`, results are kept only in the current instance's memory.

A persistent result must have a valid completion time (`completed_at`) and must not have expired, and its original validity period (expiry time minus completion time) must not exceed the `cache_ttl` of the generation using it. Neither hits nor duration corrections extend the TTL; old records rejected after the TTL is shortened do not become hits again as their remaining lifetime shrinks. Old ad cache entries without a completion time have no determinable age and are discarded; later requests query the cloud or recognize again. Cookie files and their validity are unaffected by this compatibility change.

Within the same host, reload generations with the same base directory, plugin type, and instance ID share captured persistent Cookies; when they configure the same `cache_file`, they also share completed persistent results. The new generation starts first, then the old one stops its workers, drains requests, and closes: a logout or account switch arriving late on an old connection is immediately visible to the new generation, and results the old generation completes late are merged by key rather than overwriting the new generation's results with a whole table. Instance configuration, fallback Cookies, active tasks, subtitle input, metadata, and danmaku delivery records remain private to each generation. Unchanged instances are reused directly; a configuration change creates a new instance, and closing the old instance only releases its own references without clearing shared state still used by other generations.

Completed results and duration corrections update memory first; the whole table is not saved synchronously on the task-completion or response-handling path. For each activated instance, Cookies and results each have an independent maintenance path that attempts a merged save every second; each path runs serially and does not grow with the number of requests or updates. A failed save keeps the pending state and retries, and a final flush happens when the last reference is released normally; the final flushes of the two kinds of state also run independently. Shutdown must still wait for synchronous I/O already in progress to return, and cancellation cannot force a deadline on a stuck storage operation. Abrupt termination can lose recent updates not yet written to disk; under persistent disk failure, a restart cannot be guaranteed to recover the latest results.

Shared result content is bounded jointly by the largest `cache_entries` among active generation leases and a fixed **4 MiB** encoded-byte budget; each generation's private task table still follows its own `cache_entries`. Merely preparing a configuration does not activate or enlarge the shared budget; when a generation exits, the budget shrinks to the remaining active leases, and when the last lease is released, the final budget is kept to complete the flush. When capacity is insufficient, the most recently used complete records are kept first, ties are ordered deterministically by key, and ad arrays are not truncated. The shared cache is the only source of valid results: after replacement, eviction, expiry, or revocation, old results held by any generation are no longer used for delivery or cloud write-back, and cannot be refilled into the cache from local task records. Later requests are treated as misses and may query the cloud or recognize again. Generations can still keep task diagnostics, but do not separately maintain the availability of old results. All of this uses the existing configuration; no new configuration or dependencies are needed.

After existing subtitles are obtained or ASR transcription succeeds, the timestamped text, video title, duration and source information enter a separate **in-memory input cache** before the LLM call. After the LLM returns 429, 5xx or times out, the plugin still waits for a new request according to `retry_after`; if the input cache is valid at retry time, it is reused directly, without querying Bilibili video/subtitle/audio information again, downloading audio or calling ASR. The shared cloud cache is still queried before local recognition, and a hit needs no LLM call either.

The input cache follows `cache_ttl` (default 24 hours) and `cache_entries` (default 512), with an additional 16 MiB total limit on input storage and a 256 KiB per-entry limit; when capacity runs out, the least recently used entries are evicted. Access does not extend the original TTL, and expired entries are cleaned up on access or write. The cache is isolated by video, client, Cookie and recognition/transcription configuration; failed or incomplete transcriptions are not cached. Old input is also discarded when new playback information shows a significantly changed duration.

This text is kept only in the current plugin instance's memory and is not written to `cache_file`, Cookie storage or the cloud; it is cleared when the worker stops or the instance closes, and is not restored by a new instance or after a process restart. There is no new configuration switch. On a cache hit, logs show `using cached transcript`, and JSON status provides `transcript_cached: true` and `metadata_source: transcript_cache`, without subtitle text. The disk cache for final ad intervals is still configured independently as described above.

## Audio transcription (ASR)

Disabled by default. With `asr_provider` configured, existing Bilibili subtitles are preferred; only when it is confirmed that there are no subtitles, the subtitles are empty, or subtitles cannot be obtained because of login conditions does the plugin download the current CID's audio and transcribe it, then pass the result to the existing Chat Completions model for ad recognition. The transcription service detects the language automatically; no configuration is needed. `api_url` and `model` are still required; the transcription service does not perform ad recognition. Neither cloud cache hits nor existing subtitles call ASR.

OpenAI-compatible audio transcription API; the example uses `whisper-1`, which can return segment timestamps. Add the following to the existing `bilijump {}`:

```dae
asr_provider: openai
asr_api_url: 'https://api.openai.com/v1/audio/transcriptions'
asr_api_key_env: 'BILIJUMP_ASR_API_KEY'
# Or provide the key directly; when using the line below, comment out asr_api_key_env above.
# asr_api_key: 'YOUR_OPENAI_API_KEY'
asr_model: 'whisper-1'
```

`asr_api_url` is the complete transcription URL; no path is appended automatically. When omitted, the OpenAI address above is used. It can be replaced with a third-party compatible service or a local HTTP service; an unauthenticated local service can omit the key. `asr_model` defaults to `whisper-1` and can be set to the provider's model name. Audio is uploaded as M4A via multipart, with `response_format=verbose_json` and `timestamp_granularities[]=segment`, so compatible services must support a timestamped response format. For the protocol, see the [OpenAI transcription API documentation](https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create).

Locating ads requires start and end times for the text. The official example call for [GPT Transcribe](https://developers.openai.com/api/docs/models/gpt-transcribe) returns the full text and the detected language, and the current documentation does not provide the segment timestamps this plugin needs; the [official timestamp guide](https://developers.openai.com/api/docs/guides/speech-to-text#timestamps) uses `whisper-1`. Therefore, the model name above cannot simply be replaced with `gpt-transcribe`; supporting it would require additionally implementing time alignment between audio and text.

Cloudflare Workers AI; add the following to the existing `bilijump {}`:

```dae
asr_provider: cloudflare
asr_api_url: 'https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/run'
asr_api_key_env: 'BILIJUMP_CF_AI_TOKEN'
# Or provide the token directly; when using the line below, comment out asr_api_key_env above.
# asr_api_key: 'YOUR_CLOUDFLARE_API_TOKEN'
asr_model: '@cf/openai/whisper-large-v3-turbo'
```

For Cloudflare, `asr_api_url` ends at `/ai/run`, and the plugin appends `asr_model`. Use your own account ID and an API Token with permission to call Workers AI for that account; it is independent of the `cloud_api_key` D1 shared-cache credentials. The default model is [`@cf/openai/whisper-large-v3-turbo`](https://developers.cloudflare.com/workers-ai/models/whisper-large-v3-turbo/), uploaded as Base64 JSON, reading `result.segments`. [`@cf/openai/whisper`](https://developers.cloudflare.com/workers-ai/models/whisper/) is also supported, using binary audio and reading `result.words`. Adjacent words are merged into short subtitles, preserving the original video timeline.

Common options:

| Option | Default | Meaning |
| --- | --- | --- |
| `asr_provider` | unset | `openai` or `cloudflare`; transcription is disabled when unset |
| `asr_api_key` / `asr_api_key_env` | unset | Separate transcription key or process environment variable; the two cannot be set together |
| `asr_max_audio_bytes` | `25165824` (24 MiB) | Download limit per audio file, 1–26214400 bytes allowed; the service may impose a lower limit |

Audio is obtained through Bilibili `/x/player/wbi/playurl`, selecting a lower-bitrate DASH AAC/M4A stream, compatible with `base_url` / `baseUrl` and backup URL fields; it is downloaded over HTTPS only from `bilivideo.com` / `bilivideo.cn` subdomains, without Cookies or API keys. Backup URLs are used for selection only when their format is supported, and downloads are not retried in a loop after failure. Audio and upload bodies share the host's memory budget, are released when the task ends and are not written to disk; the audio is sent to the configured transcription service.

Currently the whole audio is uploaded at once, without depending on ffmpeg and without transcoding, slicing or silent truncation. When the byte limit, memory budget or task time limit is exceeded, the original danmaku is kept and a failure is reported. The existing `task_timeout` can be raised to `5m` as needed; the total budget is still at most `10m`, covering metadata, download, transcription and ad recognition. The service's audio duration limits also apply.

HTTP 412/429, verification responses, invalid subtitle metadata and subtitle download errors do not trigger ASR. Audio information queries respect the instance's Bilibili API cooldown and cannot bypass login, payment or risk-control restrictions. Full-text-only responses, missing/invalid timestamps, Cloudflare `success:false` and empty speech results never enter ad recognition or get cached as "no ads". The transcription API, credentials, model and size limit take part in local cache isolation.

Tasks add the `audio_metadata`, `audio_download` and `transcription` stages; text status, JSON status and logs all show the subtitle source and transcription model. The selected service and model are visible as soon as the audio fallback begins, without waiting for the audio download to finish. `asr_auth` means transcription authentication failed, `audio_too_large` means the download exceeded the limit, and `asr_no_speech` means no speech was detected. Authentication failures and response bodies do not leak keys, audio or signed URLs.

## Domain and protocol matching

The plugin only captures TCP 80/443 connections to `grpc.biliapi.net`, `app.bilibili.com`, `api.bilibili.com` and `www.bilibili.com`.
Consistent with the upstream sgmodule, an enabled instance also blocks `api.biliapi.com`, `app.biliapi.com`, `api.biliapi.net` and `app.biliapi.net` with priority,
so the App cannot bypass the plugin through these uncovered fallback API domains. These four rules take precedence over normal outbound routing and use dae's `block`,
without emulating Surge's DNS No Record or TCP RST. After the instance is disabled, these plugin rules are removed on reload.

Kernel domain matching relies on the regular DNS domain-to-IP mapping; when a mapping is missing, connections that were originally eBPF direct keep passing straight through the kernel.
The plugin does not capture all TCP or all 443 connections just to read SNI/Host. If the client uses encrypted DNS, HTTPDNS or a stale cache, first confirm that resolution of the targets goes through dae.

Supported gRPC endpoints accept uncompressed and gzip frames; gzip frames without `Grpc-Encoding` are also validated and decompressed.
Data that explicitly declares another compression algorithm, corrupt frames and data over the size limit are left unchanged. Zero tasks does not necessarily mean the domains were not matched;
no recognition task is created either when the request path, Content-Type or frame format is unsupported.

## Recognition and skipping policy

Recognition is skipped when the current part is **shorter than 120 seconds**; parts of 120 seconds or longer are processed normally. The threshold matches the [upstream browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js). For a known short video, the plugin does not query the cloud, download subtitles or audio, call transcription or recognition models, rewrite short segment tables or add skip instructions; when the duration is known only after querying metadata, further recognition stops once the duration is obtained. The status is `skipped` with reason `short_video`; it is not recorded as "recognized successfully, no ads found", and this inference is not written back to the cloud. If a new valid playback duration corrects it to 120 seconds or longer, the short-video skip record can be cleared and the video re-enqueued without waiting for the old record to expire.

Duration is taken preferably from the App's `PlayView / PlayViewUnite` playback duration for the current CID, the `View` part information, or the local cache. Multi-part videos use only the current part's duration. When the cloud has ads but no duration, Bilibili video info is queried once more; on failure, risk control, or query timeout, the ad intervals are kept and only the manual `疑似广告片段，点击跳过` action is offered, without treating the unknown fraction as low. Later App metadata can update the decision without re-recognition or repeated queries.

Ad intervals must lie entirely within the known duration of the current part; out-of-range results are strictly rejected, without silently truncating the intervals or clipping only the fraction. Invalid cloud intervals fall back to local recognition, and invalid disk records are not restored; model results are also revalidated against the latest duration before publication. If, after completion, a duration lookup or shorter App metadata makes the original intervals out of range, the original result is kept for diagnostics, but further action delivery is paused; it is neither saved nor uploaded as a valid result, nor treated as a successful no-ad result. After a shared result is revoked, the old results held by all generations are invalidated; even a longer video duration received later does not revive a revoked record. Later requests query or recognize again. For example, `[290,600]` in a 300-second video does not produce an instruction jumping to 600 seconds; the same interval in a 720-second video can still jump across danmaku segments to the real end, and is not truncated to the end of the current danmaku window. When the duration is unknown but the interval itself is valid, still only manual skipping is offered.

If a task failed only because the video duration at the time was too short to contain otherwise valid ad intervals, a later valid playback duration long enough for all intervals (or confirming a short video) can clear that failure's negative cache without waiting for the backoff to end; recovery is still subject to queue capacity and API cooldown. Intrinsically invalid intervals, model or transcription service errors, authentication failures, and rate limiting do not thereby become recoverable duration errors.

The effective ad fraction is the total duration of the merged ad intervals divided by the current part's duration; overlaps are not counted twice. When the fraction **reaches 80%**, all newly added ad instructions change to `该视频可能为广告视频，点击跳过`; clicking jumps to the end of the corresponding ad interval, keeping the normal content between intervals. Below 80%, automatic skipping continues. This policy applies equally to results from the local model, the cloud, and the disk cache.

With `cache_file` configured, the known video duration is saved together with the ad intervals, so the fraction can be determined directly after a restart. If a cache entry that passes the age and TTL checks above lacks only the duration, a manual action is offered immediately and a single duration lookup is queued in the background; ads are not re-recognized, and the lookup does not rewrite the segment table of completed results. After a failed lookup, the entry is not queried again during this activation; App durations obtained later can still update the entry and be saved, without extending the TTL. Old cache entries without a completion time do not go through this lookup. Skip records for short videos are also saved locally, but are not uploaded to the cloud.

These rules only govern responses not yet returned; old instructions already in the App cache cannot be revoked. Manual cues keep the `airborne` click action and use text that differs from the automatic marker; for client support, see [automatic and manual skipping](#automatic-and-manual-skipping).

## How danmaku loads when the model is slow

With the default `wait_timeout: 0s`, danmaku responses do not wait for the model:

1. The AID/CID is taken from a mobile `PlayView` / `PlayViewUnite` request; after the playback response arrives, the current part's duration is reused and the task is enqueued early; if these endpoints are not hit, the danmaku request triggers it. Only the required video info and usable Cookies are copied, and the same video under the same client and credentials shares one task.
2. The upstream is requested normally and regular danmaku is returned without waiting for the model. The first segment table waits a bounded time for the cloud query; on a miss, while recognition is still running, the first-response timeline is subdivided according to the rules below. The background work uses the runtime HTTP client provided by the host, follows dae outbound routing, and is limited by a separate task budget.
3. After recognition completes, danmaku segments in later requests can read the cache and receive airborne actions. When an ad spans multiple segments and its skip instruction has not been returned yet, one action is added at the start of the later segment overlapping the ad, still targeting the ad's actual end time. Original danmaku and unknown protobuf fields are preserved.

**Danmaku segments already returned to the client cannot be rewritten later.** The client may preload several segments, so the first playback may miss early ads, or even all ads in that playback. This plugin records observed successful segment responses and, when recognition completes or a segment is returned, reports which ads may have missed their start and which can still be caught up through later segments; these notices appear in the dae log and `status`, not as in-app notifications.

For example, with an ad at `05:00–07:00`: if the first segment `00:00–06:00` has already returned without an airborne cue and recognition completes afterwards, the log notes that it is waiting for the second segment; if the client requests the second segment, a cue jumping to `07:00` is added at `06:00`. If the second segment has also already returned, the log notes that it cannot be updated and that you need to skip manually or make the client request danmaku again. If the client requests the first segment again and receives the skip cue near the start, later responses for the second segment no longer insert the `06:00` catch-up cue. Requesting the first segment again still returns its cue; if the original request failed, was canceled or received no cue, later catch-up is not stopped. An already returned `06:00` cue cannot be revoked. If the ad ends exactly at `06:00`, no action is inserted into the second segment.

Deduplication is decided per ad within the same client/Cookie/video, without affecting other ads. A mid-ad catch-up action is returned only once: after it has been returned successfully, it is not added again for repeated requests of the same range or for earlier or later ranges in the middle of the ad. The range containing the ad's original start can still return the normal cue on refetch; after that cue is returned, no mid-ad catch-up is added either. Concurrent requests serialize cue selection and recording after their response bodies have been read, and the processed response is authoritative.

Ordinary starts keep a display delay of up to two seconds, also limited to half of the ad's remaining duration in the current segment; cross-segment catch-up triggers at the segment start. Receiving a cue does not mean the client actually performed the skip, and it can still be missed if playback has already passed the segment start.

A segment is recorded once the plugin has finished processing a valid `DmSegMobile` response and is ready to pass it downstream; there is no client receipt/cache acknowledgment. Request failures, cancellations, undecodable responses and gRPC errors do not advance the record; valid responses with danmaku disabled are marked separately. Records are isolated by client/Cookie/video, carry over across recognition retries, and are kept only in memory; they expire after ten minutes without a new valid response, and reloads or entry eviction also clear them. This is not a reliable division into playback sessions and cannot tell whether the App reused an earlier cache.

This plugin has no active refresh channel inside the player and does not control the playback time of a browser `<video>`.

`pull_mode` is the fetch mode the client selects within the same `DmSegMobile` API; the plugin leaves request parameters unchanged. The traditional mode `pull_mode=0` (including when the field is omitted) requests fixed 6-minute segments by index and does not use the short segment table. A finite duration such as `wait_timeout: 20s` can be set so that these responses carry completed recognition results when possible. The budget starts when the current danmaku request enters the plugin and includes upstream time; a ready result is used immediately, and when recognition fails or the wait expires, normal danmaku is returned as usual. The client's own shorter timeouts still apply.

Waiting only delays the current danmaku response; it does not block the video media stream or other requests. Canceling a danmaku request only ends that request's wait and does not cancel background recognition; the shared task continues to serve later requests and the cache, bounded by `task_timeout`.

When successful subtitle metadata from mobile `DmView` or web `/x/player/wbi/v2` or `/x/player/v2` is observed, the task is enqueued early and reuses the subtitle URLs in it. These responses do not wait for the model.
The subtitle list is scanned across all tracks, skipping unsupported URLs; non-machine-translated tracks are preferred, then tracks matching the original language, then CC subtitles within the same language, and server order is kept when conditions are equal. Translated subtitles are still used when they are the only ones.
Web observation requires the CID to match the request; AID/BVID provided in the response must also match, and the subtitle task is not prewarmed when the API `code` is missing or `v_voucher` is present. Background queries also check the IDs provided in responses.
Subtitle URLs arriving later can be supplied to an already queued task; if the anonymous web subtitle query fails, newly arriving App subtitle metadata can also resume recognition, still with only one model call and without waiting for the failure backoff to expire. Playback-info prewarming, metadata reuse and the persistent cache improve first-round timing, but cannot guarantee that the model finishes before the client preloads.
After a subtitle download fails, if the App later provides a different valid URL (for example, with updated signature parameters), recognition can resume immediately; a new URL received during the download can resume it at most once within the same task budget.
The same failed URL does not trigger an immediate retry; a new URL also does not rerun a successful recognition or a model-stage failure. HTTP 401/403 from the subtitle CDN produces a hint that the URL may have become invalid and how to refresh metadata.

## Short danmaku windows

While recognition is not yet complete, this applies automatically to requests using `pull_mode=1/2`, with a fixed step of **15 seconds** and a coverage range that reuses `task_timeout`; there is no separate window switch or duration setting. When a local cache, cloud cache or current recognition result is ready, the original Bilibili segment table is kept, including results confirmed to have no ads; once the task has failed or ended, no further subdivision occurs.

For example:

```dae
task_timeout: 120s
```

This inserts 15-second boundaries in the first 120 seconds of the current indexed segment. For example, an original table of `0, 120, 360 s` becomes `0, 15, 30 ... 120, 360 s`. `task_timeout: 60s` gives `0, 15, 30, 45, 60, 120, 360 s`. All original boundaries are kept, and no boundaries are added after the range ends; original intervals already shorter than 15 seconds are not enlarged. The range never extends past the end of the current table.

Before the first response is committed, the cloud query gets one chance to wait, bounded by `cloud_timeout`; this budget starts when the current danmaku request enters the plugin and includes upstream waiting and queueing. On a hit, the original table is used; on a miss, a query failure, or when the wait budget expires, the plugin does not keep waiting for the model. Recognition state is then checked again, and short segments are used only while the task is still queued or running.

The upstream request is left unchanged. `pull_mode=0` keeps the traditional indexed response; `pull_mode=1/2` selects segments by index when `pe=0`, and `ps` can be zero or a playback-position hint sent by iOS. The rules in the response are an increasing table of time boundaries, and the first two boundaries delimit what the first response covers. When rewritten, the first response contains the complete table of subsequent segments and keeps only the danmaku within the first interval; later responses cannot be relied on to re-plan the client's requests.

When the client provides full millisecond `ps/pe`, upstream usually returns no rules; the requested interval is then used as the returned range, and normal danmaku are kept in full. Responses pass through unchanged for unknown modes, unknown rules, or boundaries beyond the requested interval. The first-response rewrite is not committed when danmaku are disabled, elements are corrupt, or body memory is insufficient.

When the first response is shortened, the plugin keeps the original pre-rewrite danmaku in memory. Later explicit-interval requests that fall entirely within the range of this data are trimmed and returned locally, with airborne instructions appended according to the recognition result at that time. For example, if the original table is `0, 120, 360 s`, the first response's data only covers `0–120 s`; later intervals such as `15–30` and `30–45` can reuse the cache, while `120–360 s` still requests Bilibili. Later boundaries listed in the segment table cannot be treated as cached data.

The danmaku cache is isolated by client, Cookie, login metadata, request options, and target endpoint, and is not written to disk. Each instance keeps at most 16 MiB, the entry count follows `cache_entries`, and usage also counts toward the host's body memory budget; entries are valid for 10 minutes, hits do not extend validity, and expired entries are cleaned up on cache access. A new first-table request fetches upstream data again; on a cache miss, insufficient range, or insufficient memory, Bilibili is requested normally. Stopping or reloading releases the cache.

A timetable already sent continues to be honored, and airborne actions are added to later intervals once recognition completes; the next indexed request can use the original table directly. Segment ranges use video time while task budgets use elapsed time, and the two are not equivalent: queueing, playback speed, seeking, and preloading can still make danmaku return before the result. Changing the segment table does not actively cancel background recognition, nor does it change the caching and cloud write-back flow after success.

Code updates require rebuilding and restarting dae; configuration-only changes can use `dae reload`, followed by reopening the video. Responses already in the App cache cannot be revoked. The client must support the first-response segment table; ignoring new boundaries can leave the remaining danmaku missing, and prefetching all intervals immediately can still miss the recognition result.

Delivery statistics merge the time intervals actually returned; `returned_segments` lists only traditional six-minute segments that are fully covered, and short windows under the same index are not marked early as having returned the whole segment. `returned_ranges` in JSON uses milliseconds, while `contiguous_through/furthest_through` still use seconds. At most 1024 disjoint intervals are kept; beyond that, `coverage_incomplete` is set and unconfirmed delivery opportunities show `coverage_unknown`.

`dae plugins bilijump status` shows the fixed step, the coverage range, and the returned contiguous range. In `--json`, `danmaku_window_ms` is `15000` and the coverage range is `task_timeout_ms`. During continuous playback, the coverage range should keep growing; also check that normal danmaku in the App look correct. Delivery status only shows that responses were processed; an actual ad skip still requires the recognition result, the airborne instruction, and client Chronos support to all take effect.

## Bilibili API returns 412

`Failed while fetching video info: HTTP status 412` means the server rejected the extra web video info request made by dae; it does not show that MITM failed to capture playback traffic. Nor can the HTTP status alone establish whether the cause is the Cookie, the egress IP or a particular risk-control condition.

Local recognition now prefers to reuse metadata the client has already obtained:

- The current CID duration in `PlayView` / `PlayViewUnite` playback responses (milliseconds converted to seconds).
- The video title and each CID's part duration in `View` responses; the total video duration is never used in place of the current part.
- Valid subtitle URLs in `DmView` or web player responses.

Once a reliable duration is available, `/x/web-interface/view` is no longer requested just to get video info. If the title has not appeared yet, recognition starts with the subtitles; a title arriving later can be added to the task. The web info API is requested only when a reliable duration is missing. Web video info already obtained is also reused within the same task, so it does not need to be queried again after a subtitle URL arrives.

Playback metadata is isolated by client source, Cookie context and AID/CID and kept only in bounded memory, for at most 10 minutes or the shorter `cache_ttl`. Observing `View` does not queue every part for recognition. Valid playback metadata that arrives later can resume a task previously interrupted by a video info failure, without retrying the rejected video info API.

Extra video/subtitle/audio info API requests from the same Bilijump instance run serially. After HTTP 412, 429 or Bilibili API `code=-412/-352/-509`, the instance pauses further extra API requests for `retry_after`. A response with HTTP 200 and `code=0` but containing `data.v_voucher` is also treated as requiring verification and enters the same cooldown; logs only state that verification is required and do not output the voucher value. Other videos do not keep sending their own requests, nor do they extend this cooldown; there is no timed background retry. The cloud cache, subtitle/audio CDN, transcription service, model, and the client's own requests are not affected by this gate. Tasks that already have playback metadata and subtitles can still be recognized.

`Bilibili API:` in `status` shows the number of actual requests, playback metadata reuses, rejections, requests skipped during cooldown, and the cooldown end time. Tasks whose request was skipped show `Waiting before ...` and do not count as new `failed_attempts`; see `bilibili_api` in JSON. `metadata_source=playback/web_api` in tasks and logs indicates which video info source this recognition used.

If rejections persist, check the `outbound` of `domain=api.bilibili.com event=download_dial` in the same period. Background API queries follow dae's runtime download routing and may use a different egress from the App's original connection. The plugin does not change your routing automatically, nor does it pretend that another outbound will necessarily solve 412; for persistent rejections, confirm that the egress can reach Bilibili normally, then wait for the cooldown or supply metadata through a new playback request.

## API cloud cache

The cloud cache implementation is compatible with the Cloudflare D1 protocol used by the upstream [browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js#L290)
and [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js).
`cloud_cache` defaults to `true` and uses the browser extension's default endpoint and public client credentials, with no extra configuration needed.
`cloud_writeback` defaults to `false`, so shared results are only queried; enable it explicitly when you want to share local recognition results.

```dae
bilijump {
  # Keep the existing model settings such as api_url and model.
  cloud_cache: true        # Enabled by default; set to false to disable.
  cloud_writeback: false  # Set to true to enable result writeback.
  cloud_timeout: 3s
}
```

`cloud_api_url` defaults to the upstream [shared D1 query endpoint](https://api.cloudflare.com/client/v4/accounts/34c49ed8e1d2bd41c330fb65de4c5890/d1/database/c1ad567a-2375-49b4-83e2-d1de52a0902f/query).
The default token comes from the browser extension's public client configuration. It can be overridden with `cloud_api_key` or `cloud_api_key_env`; the two cannot be set together.
You can also specify your own compatible endpoint; the built-in token is used only for the upstream endpoint whose URL exactly matches the default, and is never sent automatically to a custom endpoint.
Tokens required by a self-hosted endpoint must be configured explicitly; endpoints without authentication can omit the token. Cloud cache tokens are never mixed with model keys or Bilibili Cookies.
`cloud_writeback: false` only queries, and `cloud_cache: false` disables all cloud operations; enabling writeback requires querying to be enabled as well.

The processing order is **local cache → cloud query by CID → subtitles or optional audio transcription → model recognition → writeback on success**:

- A cloud hit needs no subtitles or model configuration and keeps the cloud model source; an empty `ads: []` is also a successful hit. When there are ads, the video duration is needed to choose automatic or manual skipping; an existing duration is reused first, and if it is missing, Bilibili video info is queried once. A failed lookup does not discard the cloud result; manual skipping is used instead, see [recognition and skipping policy](#recognition-and-skipping-policy).
- The query uses `SELECT data,model,title FROM bilijump WHERE cid = ? LIMIT 1`. The JSON in `result[0].results[0].data` is read, and timestamps may be numbers or numeric strings.
- Only validated local recognition results are written back, including "no ads"; missing subtitles, Cookie problems and recognition failures are never written back. Cloud hits are not written back again either.
- Writes use the upstream's nine columns: `aid,bid,cid,data,subtitle,title,type,model,tokens`. On a CID conflict, only `data,subtitle` are updated; the other columns keep their existing upstream values.
- `data` contains `ads` and a nonempty `msg`; ad intervals use original-video seconds. The current model only extracts intervals, and the compatibility fields `product_name` and `ad_content` are written as empty strings.
  `subtitle` is empty, `type` is `字幕` or `音频` depending on the input source, and token usage takes the value actually returned by the model, or `null` when missing. Subtitle text, Cookies, model keys and client addresses are never uploaded.
- Writeback runs after a successful recognition has been published, so requests waiting for danmaku need not wait for writeback; a failure keeps the local result and records the cloud write failure separately. Counts never report "injected" as "skipped".

Queries and writeback use the daemon's runtime HTTP client, follow dae outbound routing and do not follow redirects.
`cloud_timeout` defaults to 3 seconds and must be greater than 0 and at most 30 seconds; queries are also bounded by `task_timeout`.
Writeback uses a separate `cloud_timeout` and is completed by the same worker before it accepts the next task; reload/stop cancels it and waits for it to finish.
When the query fails or the record is invalid, local recognition continues if a model is configured. Without a model configuration, a cloud miss enters `retry_wait`, and the next matching request queries again after the backoff ends.

What is shared with the upstream is the per-CID result, not partitioned by model, Cookie or client. The cloud protocol has no TTL; locally, successful and skipped results are still kept for `cache_ttl`,
so new cloud revisions are not queried while the local entry still hits. After the cloud cache URL, credentials or switch change, local keys from the old cloud cache context are not reused.
For `pull_mode=1/2`, the first rewritable segment table gives the cloud query a wait of up to `cloud_timeout`, so that the original table is kept on a hit. Later explicit-interval requests add no such wait, and neither mode waits for model recognition. In the traditional `pull_mode=0` mode, waiting for cloud or model results is controlled solely by `wait_timeout`.

In `status`, `success/cloud` indicates a cloud result, and ad intervals are shown as usual; `--json` also includes `source`, `model`,
`cloud_write` (`pending/saved/failed/canceled`) and `cloud_error`. If, before writeback, the latest duration puts the result out of range or turns the video into a short video, it is marked `invalid_result/short_video` respectively and the upload is omitted, without counting as an HTTP write failure. `Cloud:` separately shows counts of hits, misses, query failures, pending writebacks, saved writebacks and writeback failures.
When disabled, it explicitly shows `Cloud: disabled (local recognition only)` and no cloud queries are made.
The first enablement switches the local cache context; replaying a video starts a query, without deleting the whole cache.
Cloud read/write failures are not mixed into the failure/retry counts of successful recognition tasks. These counts reset when the instance is rebuilt and are kept when an unchanged instance is reused.

## Automatic and manual skipping

When the plugin is enabled, it processes the Chronos resource descriptions in `bilibili.app.view.v1.View/ViewProgress` and
`bilibili.app.viewunite.v1.View/ViewProgress` responses, replacing `md5` and `file` and removing the original `sign`.
The client then downloads the modified Chronos and performs automatic skipping when it receives an `airborne` danmaku whose content is `空指部已就位`;
this content is a fixed marker recognized by the client. No additional sgmodule needs to be loaded, nor does this JavaScript need to run inside dae.

Manual mode keeps the same `airborne` target and click action but changes the content to `该视频可能为广告视频，点击跳过` or `疑似广告片段，点击跳过`. The automatic path of the pinned Chronos version matches only the fixed marker above, so these two cues do not skip on their own; only clicking a cue jumps to the end of the corresponding ad.

Version mapping follows [Sparkle](https://github.com/kokoryh/Sparkle/blob/a4e25fb8befb8e91d20b131e92b5396507fc6b7a/src/script/bilibili/protobuf/handler.ts#L158),
and resources are pinned to [Chronos commit 69a8996](https://github.com/kokoryh/chronos/tree/69a8996b1f1311b606021e3f194b0390280ab618).
Known MD5 values match exactly; unknown versions follow the upstream approach and select the universal, HD or international resource by User-Agent.
An unknown MD5 does not mean model recognition failed; it means there is no exact version mapping and the fallback resource has been written into the response, but its compatibility with the current client has not been verified.
Logs use `selection=edition_fallback compatibility=unverified` and also show `original_md5`, the target `chronos` and `edition`.
Each instance keeps the most recent 64 MD5/edition-branch combinations; the first occurrence of a combination is logged at **warn**, repeated rewrites only at **debug**, and counting restarts after a reload.
Already replaced versions are no longer misidentified as unknown versions. Missing or corrupt resource descriptions, duplicate fields, unsupported encodings and error responses are left unchanged.

The client must be able to reach `raw.githubusercontent.com` to download resources; that connection follows existing dae routing.
`Bilijump: Chronos resource updated for automatic skipping` means the resource description was written into the response; it does not prove that the client downloaded or loaded it successfully.
After updating dae and restarting the service, reopen the video to trigger `ViewProgress`; if necessary, fully quit and reopen the App.
Resource selection and danmaku injection provide no client skip acknowledgment; `injected` only counts airborne actions written into responses.

Automatic skipping still depends on the App being compatible with the resource version, the client loading the resource in time, and the ad danmaku arriving before its trigger time.
If background recognition is too late, the danmaku segment has already returned, or playback has passed the trigger point, automatic skipping is not guaranteed for the current playback.

## Cookies and recognition limits

The plugin captures request Cookies that actually pass through MITM on `api.bilibili.com`, `app.bilibili.com`, `www.bilibili.com` and `grpc.biliapi.net`. They are isolated by the client source IP seen by dae; login Cookies for at most 256 sources are kept, and they are invalidated more than 1 hour after the last capture of a non-empty `SESSDATA`; merely using the cache or receiving device Cookies does not extend their validity. The cache is reused across videos; by default, unexpired login state is restored after reload or restart, and restoring does not extend validity; a changed source IP requires capturing again, and IPv4 and IPv6 are cached separately. Multiple users sharing one source IP cannot be told apart, so IP isolation must not be understood as user authentication; when a fixed account is needed, disable automatic capture, use explicit credentials and restrict the host's client scope.

`persist_cookie` defaults to `true` and saves Cookie state through the host's `plugin.Services.Storage`; no separate file needs to be specified. The default instance `bilijump` uses the path `/var/lib/dae/plugins/state/bilijump/cookies.json`; an instance named `personal` uses `/var/lib/dae/plugins/state/bilijump@personal/cookies.json`. `DAE_LOCATION_CACHE` can replace the base directory `/var/lib/dae`, and special instance names are URL-path-escaped (including `@`). Paths do not change with the number of instances, so adding instances does not move existing state. Different instances of the same type are stored separately, and a stable instance name can be reused across reloads and restarts. The file is versioned JSON containing source IPs, allowlisted Cookies and the last capture time; its permissions are `0600`, new directories use `0700`, and it is not encrypted. Explicitly configured `cookie` / `cookie_env`, request Cookies from unknown sources and statistics counters are not written to this file.

Cookies use a bounded maintenance path independent of the result cache, attempting a merged save of changes every second; after all generations referencing the state have drained and released it, the last reference flushes, and an empty cache deletes the file. The final flushes of the two kinds of state also do not wait on each other serially. Account changes, explicit clears, expiry, and capacity eviction are reflected in later snapshots. Disk restore runs only once, on the first actual use of the shared state, triggered by the maintenance task after activation or by the first request; afterwards, all generations read the same in-memory state directly, without rereading the disk after old instances close. Preparing a configuration neither reads the disk nor modifies credentials; abandoning a preparation only releases its own references and does not overwrite shared state with the candidate instance's private snapshot.

A save failure at runtime keeps the in-memory source of truth and a pending-write flag, keeps retrying in the background, and is reported in status and logs. An error from the final save is only recorded as a diagnostic and is not escalated to a dae shutdown or reload failure; a later acquisition on the same host can keep using the unsaved state and retry. Shutdown must still wait for synchronous storage operations already in progress to return, however, and cancellation cannot force-interrupt stuck I/O, so shutdown or reload is not guaranteed to finish within a fixed time. Files that fail to read, are corrupt, or have an unknown version are not used as login credentials; the plugin continues with memory and explicit configuration, and overwrites or clears the old snapshot on the next successful save, so that a logout during the failed restore is not overridden by the old login state. Abrupt termination can lose recent updates not yet saved, including logouts; **if the disk stays unwritable and the process exits, a restart cannot be guaranteed to restore the latest logout state**.

Setting `persist_cookie: false` captures in the current instance's memory only, while `capture_cookie: false` disables both capture and its persistent restoration; neither borrows the persistent Cookie state shared across generations, nor reads or writes an existing Cookie file, and captures made while disabled are not persisted by another generation on its behalf. Re-enabling still judges validity by the original time. Calling the factory returned by `Configure` directly without providing `Services.Storage` also uses memory; without `Services.SharedStates`, state is not shared across generations. To clear existing disk state, delete the file above after disabling the instance.

Only `SESSDATA`, `bili_jct`, `DedeUserID`, `DedeUserID__ckMd5`, `buvid3` and `buvid4` are kept. Cookies are sent only to fixed Bilibili APIs; the subtitle and audio CDNs receive no Cookies, the ad recognition model receives only the title, duration, subtitles and its own API key, and with ASR enabled the transcription service receives the audio and its separate transcription key. The runtime client uses no `Cookie jar` and does not follow redirects automatically. Set `capture_cookie: false` to use only explicit credentials.

Login credentials are selected in this order: a nonempty `SESSDATA` in the current request → the login cache for the same source IP → login credentials in `cookie` / `cookie_env`. Requests carrying only device fields such as `buvid3` neither overwrite the login cache nor shadow fallback credentials; each source's Cookies are selected as a whole set, without splicing account fields together. An explicitly empty `SESSDATA`, an empty `DedeUserID` or a `DedeUserID` inconsistent with the cache clears the old login cache; when the cache has no account identifier and a new request carries one, the plugin also waits for login credentials again. A new request carrying a nonempty `SESSDATA` replaces the cache entirely. Without a source IP, captured values are used only for the current request and are not shared through the cache. A recognition task uses the credentials selected when it was queued and does not switch accounts while running.

The `Cookies` line in `status` shows whether automatic capture is on, whether login credentials are configured, the number of unexpired login cache entries, and cumulative counts of credentials selected from the request, the cache and the configuration, and of missing credentials; it also shows the number of invalidations caused by expiry removal, account changes or explicit clearing. `persistence` indicates that persistence is attached, `restored` is the number of logins from the first restore of this shared state, `pending` indicates unsaved changes, and `errors` is the number of restore/save failures. Restore, expiry and persistence error diagnostics follow the lifetime of the shared resource and are not reset by rebuilding an instance; credential selection and active invalidation counts still belong to each instance, reset when the instance is rebuilt and are kept when an unchanged instance is reused. Selection counts measure requests passing through the plugin, not recognition tasks; the presence of `SESSDATA` does not mean the server has verified it as valid. The statistics contain no Cookie values or client addresses.

**MITM can only obtain Cookies that requests actually carry.** The App's gRPC login metadata/access token cannot be used directly as a web `SESSDATA`. If a usable subtitle URL returned to the App has already been observed, the subtitles can be downloaded directly; otherwise `cookie_env` may be needed, or Bilibili can be visited in a logged-in browser on the same source device. Without ASR, missing subtitles or an expired login keep the original danmaku; with ASR enabled, audio transcription can be attempted. When the API requires a new WBI signature or requests are rate-limited, the original danmaku is still kept, and the log records the specific reason.

Intervals returned by the model must be valid numbers within the current part's duration; overlapping intervals are merged. Airborne actions are added only to danmaku time windows overlapping the ad (6 minutes for traditional segments), use the real CID, and avoid duplicating an existing action with the same target in the same response; while no valid instruction for the same ad has been returned in an earlier window, the catch-up opportunity in later windows is kept. The model may misjudge; automatic skipping is performed on the client by the Chronos resources described above.

## Support scope and verification

Currently supported are regular video requests (`type=1`) to `bilibili.community.service.dm.v1.DM/DmSegMobile` on `grpc.biliapi.net` / `app.bilibili.com`, including single-message gRPC, HTTP/gRPC gzip, and preservation of unknown fields and trailers. Responses with a nonzero `DmSegMobileReply.state` or ambiguous field encoding are not injected, respecting the server's state of disabled danmaku. Unrecognized encodings and corrupt or over-limit messages pass through unchanged. The request snapshot limit is 64 KiB, the response and decompressed message limit is 4 MiB, and the model subtitle input limit is 256 KiB; exceeding a limit never truncates the input and then claims recognition is complete.

Local recognition prefers existing Bilibili subtitles, with OpenAI Whisper-compatible or Cloudflare Workers AI transcription configurable as a fallback; cloud hits can directly use upstream cached recognition results from subtitles or audio. There is no web player skipping or HTTP/3 decryption, and enhancements of the original sgmodule such as home-page cleanup are not included. When stacked with other rewriting plugins on the same request, the host's configuration order applies; enabling only one set of airborne injection logic is recommended.

Offline tests cover asynchronous recognition, caching, cancellation, credential isolation, D1 cache reads/writes and error fallback, Chronos version mapping, automatic-skip markers and gRPC rewriting without using real accounts or paid models; end-to-end verification with real iOS/Android Apps is not yet complete.

## Logs and status

```sh
dae plugins status                             # Summary of all plugins
dae plugins bilijump status                     # Tasks, subtitle sources and ad intervals
dae plugins bilijump status --instance personal  # Filter by instance ID
dae plugins bilijump status --json               # Full task details
```

The command queries the daemon through the local `/var/run/dae.sock`; it does not need `api_port` and does not start recognition tasks. `global.log_level: info` shows queueing, each processing stage, recognition results and danmaku injection. Logs and status include BV/CID, title, model and ad intervals, but not client IPs, Cookies, API keys, subtitle text or signed URLs.

The top of the status uses a separate `Task:` line for the total time limit of the whole recognition flow (excluding queueing time), `Recognition:` shows the ad recognition model, and `ASR:` shows the transcription service/model; it shows `disabled` when transcription is not enabled. The `prefix` of `Danmaku window:` indicates that `task_timeout` is reused as the short-segment coverage range. The configuration summary only indicates available capabilities; task stages and sources describe the processing path actually taken.

| Column | Meaning |
| --- | --- |
| `STATE` | Current stage or result; `success/cloud` means a shared cache hit, `skipped/short_video` means recognition was skipped for a short video, `(#2)` means the second attempt |
| `SUBTITLES` | Source on a single line: `bilibili` is existing subtitles, `openai` / `cloudflare` is audio transcription, and the suffix `(cached)` means reused input; a direct cloud cache hit shows `not needed`, an unknown source shows `-`. The transcription model is shown in `ASR:` at the top; the model actually used by the task is kept in details and JSON |
| `MODEL` | Ad recognition model being requested or actually returned; a cloud hit shows the model in the record; `-` when unknown |
| `ADS` | Ad intervals on the original video timeline; `none` means success with no ads, `-` means no successful result yet |
| `ELAPSED` | Elapsed time of the whole task; `Now:` in `Details:` also lists the current step and its elapsed time |
| `CONTEXTS` | Number of client/Cookie contexts when the same video has several |

Subtitle source, model, intervals and elapsed time all belong to the same attempt. The table is merged by BV/CID, showing running tasks first, then queued tasks, and otherwise the most recent attempt; a missing title can be filled in from other contexts. `Details:` groups stages, playback policy, danmaku delivery and errors by video and context, listing identity, model and subtitle source only once in each detail block; the state and elapsed time of other contexts are also kept. Repeated handling advice uses `Action: [n]` to reference `Actions:` at the end, so retry rules and client execution limits are explained only once. Context and advice numbers are valid only within the current report. All statistics and diagnostics are still shown by default. Titles and models are truncated to 48 and 32 columns respectively in the table; details and JSON keep the full values.

`Danmaku:` in details shows returned segments (`returned`), the boundary returned contiguously from the first segment (`contiguous`), the furthest observed boundary (`furthest`) and closed segments (`closed`); the following `Ad` lines list each ad's delivery/catch-up status. `cue returned` and `best-effort cue returned` only prove that the action was written into a response; they cannot confirm client caching, playback position or skipping. For details, see [danmaku loading](#how-danmaku-loads-when-the-model-is-slow).

`Playback:` in the details shows short-video skips and manual-skip decisions for a high ad fraction or unknown duration, as well as paused delivery when ad intervals do not match the current duration. Failed duration lookups are shown separately in diagnostics and are not counted as ad recognition failures; a late duration changes the delivery policy of a completed result without completing the task again or adding recognition attempts.

| Final state | Meaning and handling |
| --- | --- |
| `no_subtitle` | Access conditions are clear but no usable subtitles exist; a normal skip that does not count as a failure |
| `missing_cookie` / `invalid_cookie` | Login credentials are missing or the server requires logging in again; provide or update the Cookie as prompted |
| `retry_wait` | Retryable failures such as HTTP 412/429, 5xx and connection errors; after the cooldown, a new matching request is still required, with no automatic retry |
| `failed` | Other failures such as authentication failures and invalid model results; `Details:` shows the failed stage, reason and advice |

When ASR is enabled, unavailable subtitles first trigger an audio fallback attempt; the table above shows the final result. An empty response without access evidence is not inferred as no subtitles. `retry cooldown` means cooling down, and `awaiting request` means waiting for a new request. Cloud writeback failures are reported separately, and successful local results remain usable.

`status --json` returns an object containing `plugins` and `buffer_memory`. Each instance's `details` in `plugins` contains the report described below; the top-level `buffer_memory` holds host-provided process-wide buffer statistics and is kept even when there are no active instances.
The report keeps raw seconds, not truncated to the text display precision. Main fields:

| Scope | Fields |
| --- | --- |
| Instance | `configured_model`, `task_timeout_ms`, `transcription: {enabled, provider, model}`, plus `cloud_cache`, `bilibili_api` and `cookies` statistics |
| `tasks[]` | Video identifiers, title, `state`, `stage`, `reason`, `attempt`, time fields, `source` (`model/cloud/cache`), `model`, `requested_model`, `segments` |
| Skip policy | `duration` is the current part's length in seconds, `ad_fraction` is the ad fraction (0–1); `skip_mode` is `automatic`, `manual_advertisement`, `manual_unknown_duration`, `short_video`, or `invalid_result` for paused delivery; `metadata_error` records a failed duration lookup |
| Subtitle input | `transcript_source`, `transcription_model`, `transcript_cached: true` on a hit; `metadata_source` is `playback/web_api/transcript_cache/local_cache` |
| Danmaku delivery | `danmaku.returned_segments`, `returned_ranges`, `closed_segments`, `contiguous_through`, `furthest_through`, `last_response_at`, `ads`; suggestion states are `awaiting_segment/late_partial/late_unrecoverable/cue_returned/continuation_returned/coverage_unknown` |
| Short danmaku windows | `danmaku_window_ms` is the fixed step, and `task_timeout_ms` also determines the prefix range; returned intervals are in the danmaku delivery fields; see [window details](#short-danmaku-windows) |
| Multiple contexts | `tasks[].contexts[]` keeps full snapshots of each task; the first entry corresponds to the task selected for the table, and a single context does not repeat it |

The report includes all queued/running videos and up to 20 recently completed videos. `Current` counts actual task entries and can exceed the number of merged table rows; `cached` includes tasks that successfully returned an empty ad list, and `skipped` counts short videos separately. Disk results store the hash key, intervals, known duration, completion time and expiry time; their source is shown as `cache`, and the original recognition source, model and elapsed time cannot be restored; delivery status can still be shown after a new danmaku request arrives.

`totals` accumulate from instance start, reset when a configuration change rebuilds the instance, and are kept when an unchanged instance is reused. `started/succeeded/failed/retries` count attempts actually started, succeeded and failed, and failure retries already started, respectively; `skipped` counts short-video skips in this activation, and missing subtitles and the two kinds of Cookie problems are counted separately. Text output uses `failed_attempts` to distinguish them from the number of current failed entries, and `cues_added` for JSON `injected`, which is not a skip count. Requests omitted during the API cooldown do not count as new failed attempts, and merely looking up the duration for an old cache entry does not count as a new round of recognition.

In logs, `elapsed` is the task's elapsed time and `step_elapsed` is the last step's elapsed time; cloud writeback uses `write_elapsed` separately. Local model logs use `source=<model name>`, and cloud hits use `source=cloud model=<model name in the record>`; `requested_model` is added when the name returned by the API differs from the requested name. Diagnostics provide the service, status code, `hint` and retry time, and do not guess the rejection reason from HTTP 412.

## Protocol references

Fields follow a pinned version of the [Bilibili API archive](https://github.com/pskdje/bilibili-API-collect/tree/271b123a083698bf576101c21f534b3418768a43): [danmaku](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/community/service/dm/v1/dm.proto), [web player](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/docs/video/player.md), [playback info](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playurl/v1/playurl.proto), [new playback info](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playerunite/v1/playerunite.proto), [View](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/view/v1/view.proto).

The archive is not guaranteed to cover the current client: video IDs are still read as 64-bit, and the airborne action extension fields follow the Surge script above. Title/part observation currently covers the old `View`, while the new `PlayViewUnite` provides the duration. The Chronos unknown-version fallback still needs client verification; for resource addresses and version mapping, see [automatic and manual skipping](#automatic-and-manual-skipping).
