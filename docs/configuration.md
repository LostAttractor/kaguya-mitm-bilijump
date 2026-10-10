# Bilijump Native Go Example Plugin

`bilijump` passes Bilibili video subtitles to an LLM to recognize embedded ads, then appends `airborne` actions to mobile danmaku responses. It implements the public interface of `github.com/daeuniverse/dae/component/plugin` directly and demonstrates the combination of background tasks, per-video deduplication, client credential isolation, caching and protobuf middleware.

The recognition flow follows the [Bilijump browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js), and the danmaku fields and actions follow the [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js) at the same revision. This plugin uses its own task queue, recognition prompt and local cache, and does not require loading the sgmodule.

The mobile metadata fields have also been checked against [bilireq's protobuf definitions](https://github.com/SK-415/bilireq/blob/4151478d2765eebe8d91280685b462bdab56e9ea/bilireq/grpc/protos/bilibili/community/service/dm/v1/dm.proto). These are community implementations of the client protocol and need re-verification as the Bilibili client changes.

## Configuration

First install and trust the certificate following `docs/zh/configuration/mitm-certificate.md` in the dae source, then merge the following into your configuration. API keys are provided through the dae **process environment**; when running as a system service, set them in the service environment, not only in an interactive terminal.

See [examples/dae.conf](../examples/dae.conf) for the full configuration, including model parameters, task budgets, cache and Cookie settings. The `bilijump` instance goes in the top-level `plugins {}`; `mitm {}` only manages the certificate and client switches. All `bilijump { ... }` snippets below go inside `plugins {}`.

`api_url` is the full Chat Completions URL; the plugin does not append a path. HTTPS services and self-configured local HTTP models are supported. Requests use `model`, `messages` and `stream: false`; the response is read from `choices[0].message.content`. `api_key` can replace `api_key_env`, and `cookie` can replace `cookie_env`; the same secret cannot be configured from both sources. Local models without authentication can omit the API key.

`task_timeout` covers the whole task, including video info, subtitles, optional audio download/transcription and model calls; the maximum is 10 minutes. `workers` is 1–16; `queue_size` is 1–1024; `cache_entries` is at least their sum and at most 8192. The cache TTL is at most 30 days; the failure retry interval is at least 1 second and no longer than the cache TTL. When the queue is full, the current danmaku is returned as usual, and later requests can try to enqueue again.

`wait_timeout` and `task_timeout` are both business settings of `plugins.bilijump`. The host does not know about these two parameters; the Surge plugin's `script_timeout` and the sgmodule script `timeout` control the JS execution budget and are unrelated to the background recognition and response waiting here.

A relative `cache_file` is resolved against `DAE_LOCATION_CACHE`. The file is replaced atomically, has permissions `0600`, and stores only hashed keys, ad intervals and expiry times; it does not store Cookies, API keys or subtitles. Different instances should use different files. After the model, endpoint, recognition prompt, client source or Cookie changes, results from the old context are not reused. Successful empty ad lists are cached too; failures, missing subtitles and credential problems are kept only in memory and must not be treated as "no ads". A reload cancels old tasks, and the new instance can read successful results already saved.

After existing subtitles are obtained or ASR transcription succeeds, the timestamped text, video title, duration and source information enter a separate **in-memory input cache** before the LLM call. After the LLM returns 429, 5xx or times out, the plugin still waits for a new request according to `retry_after`; if the input cache is valid at retry time, it is reused directly, without querying Bilibili video/subtitle/audio information again, downloading audio or calling ASR. The shared cloud cache is still queried before local recognition, and a hit needs no LLM call either.

The input cache follows `cache_ttl` (default 24 hours) and `cache_entries` (default 512), with an additional 16 MiB total limit on encoded data and a 256 KiB per-entry limit; when capacity runs out, the least recently used entries are evicted. Access does not extend the original TTL, and expired entries are cleaned up on access or write. The cache is isolated by video, client, Cookie and recognition/transcription configuration; failed or incomplete transcriptions are not cached. Old input is also discarded when new playback information shows a significantly changed duration.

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

## How danmaku loads when the model is slow

With the default `wait_timeout: 0s`:

1. The AID/CID is taken from a mobile `PlayView` / `PlayViewUnite` request; after the playback response arrives, the current part's duration is reused and the task is enqueued early; if these endpoints are not hit, the danmaku request triggers it. Only the required video info and usable Cookies are copied, and the same video under the same client and credentials shares one task.
2. The upstream is requested normally and regular danmaku is returned without waiting for the model. The background work uses the runtime HTTP client provided by the host, follows dae outbound routing, and is limited by a separate task budget.
3. After recognition completes, danmaku segments in later requests can read the cache and receive airborne actions. When an ad spans multiple segments and its skip instruction has not been returned in an earlier segment, an action is added at the start of the later segment overlapping the ad, still targeting the ad's actual end time. Original danmaku and unknown protobuf fields are preserved.

**Danmaku segments already returned to the client cannot be rewritten later.** The client may preload several segments, so the first playback may miss early ads, or even all ads in that playback. This plugin records observed successful segment responses and, when recognition completes or a segment is returned, reports which ads may have missed their start and which can still be caught up through later segments; these notices appear in the dae log and `status`, not as in-app notifications.

For example, with an ad at `05:00–07:00`: if the first segment `00:00–06:00` has already returned without an airborne cue and recognition completes afterwards, the log notes that it is waiting for the second segment; if the client requests the second segment, a cue jumping to `07:00` is added at `06:00`. If the second segment has also already returned, the log notes that it cannot be updated and that you need to skip manually or make the client request danmaku again. If the client requests the first segment again and receives the skip cue near the start, later responses for the second segment no longer insert the `06:00` catch-up cue. Requesting the first segment again still returns its cue; if the original request failed, was canceled or received no cue, later catch-up is not stopped. An already returned `06:00` cue cannot be revoked. If the ad ends exactly at `06:00`, no action is inserted into the second segment.

Deduplication is decided per ad within the same client/Cookie/video, without affecting other ads. The segment containing the earliest returned cue may still be retried; later segments no longer add it again. Concurrent requests serialize cue selection and recording after their response bodies have been read, and the processed response is authoritative.

Ordinary starts keep a display delay of up to two seconds, also limited to half of the ad's remaining duration in the current segment; cross-segment catch-up triggers at the segment start. Receiving a cue does not mean the client actually performed the skip, and it can still be missed if playback has already passed the segment start.

A segment is recorded once the plugin has finished processing a valid `DmSegMobile` response and is ready to pass it downstream; there is no client receipt/cache acknowledgment. Request failures, cancellations, undecodable responses and gRPC errors do not advance the record; valid responses with danmaku disabled are marked separately. Records are isolated by client/Cookie/video, carry over across recognition retries, and are kept only in memory; they expire after ten minutes without a new valid response, and reloads or entry eviction also clear them. This is not a reliable division into playback sessions and cannot tell whether the App reused an earlier cache.

This plugin has no active refresh channel inside the player and does not control the playback time of a browser `<video>`.

To make the first danmaku response carry results when possible, set a bounded duration such as `wait_timeout: 20s`, no greater than `task_timeout`. This budget starts when the current danmaku request enters the plugin and includes the wait for upstream response headers; it only waits for the shared task of the current video. On timeout, a full queue or recognition failure, the original response is returned. Waiting delays this danmaku response but does not block the video media stream or other requests; the client's own shorter timeouts still apply. Canceling one request only ends that request's wait; the background task keeps serving other requests and the cache.

When successful subtitle metadata from mobile `DmView` or web `/x/player/wbi/v2` or `/x/player/v2` is observed, the task is enqueued early and reuses the subtitle URLs in it. These responses do not wait for the model.
The subtitle list is scanned across all tracks, skipping unsupported URLs; non-machine-translated tracks are preferred, then tracks matching the original language, then CC subtitles within the same language, and server order is kept when conditions are equal. Translated subtitles are still used when they are the only ones.
Web observation requires the CID to match the request; AID/BVID provided in the response must also match, and the subtitle task is not prewarmed when the API `code` is missing or `v_voucher` is present. Background queries also check the IDs provided in responses.
Subtitle URLs arriving later can be supplied to an already queued task; if the anonymous web subtitle query fails, newly arriving App subtitle metadata can also resume recognition, still with only one model call and without waiting for the failure backoff to expire. Playback-info prewarming, metadata reuse and the persistent cache improve first-round timing, but cannot guarantee that the model finishes before the client preloads.
After a subtitle download fails, if the App later provides a different valid URL (for example, with updated signature parameters), recognition can resume immediately; a new URL received during the download can resume it at most once within the same task budget.
The same failed URL does not trigger an immediate retry; a new URL also does not rerun a successful recognition or a model-stage failure. HTTP 401/403 from the subtitle CDN produces a hint that the URL may have become invalid and how to refresh metadata.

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

- A cloud hit needs no Bilibili video info, Cookie, subtitles or model configuration, and keeps the cloud model source and title. An empty `ads: []` is also a successful hit.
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
With `wait_timeout: 0s`, the first danmaku does not wait for the cloud query either; to make this response wait for the result, use the existing bounded wait setting.

In `status`, `success/cloud` indicates a cloud result, and ad intervals are shown as usual; `--json` also includes `source`, `model`,
`cloud_write` (`pending/saved/failed/canceled`) and `cloud_error`. `Cloud:` separately shows counts of hits, misses, query failures, pending writebacks, saved writebacks and writeback failures.
When disabled, it explicitly shows `Cloud: disabled (local recognition only)` and no cloud queries are made.
Older versions disable queries by default, and their CLI omits the `Cloud:` line entirely when disabled. After updating the binary and restarting the daemon, queries are enabled by default;
if an existing configuration explicitly sets `cloud_cache: false`, remove that line or change it to `true` to use the default behavior.
The first enablement switches the local cache context; replaying a video starts a query, without deleting the whole cache.
Cloud read/write failures are not mixed into the failure/retry counts of successful recognition tasks. All these counts reset when the instance reloads.

## Automatic skipping

When the plugin is enabled, it processes the Chronos resource descriptions in `bilibili.app.view.v1.View/ViewProgress` and
`bilibili.app.viewunite.v1.View/ViewProgress` responses, replacing `md5` and `file` and removing the original `sign`.
The client then downloads the modified Chronos and performs automatic skipping when it receives an `airborne` danmaku whose content is `空指部已就位`;
this content is a fixed marker recognized by the client. No additional sgmodule needs to be loaded, nor does this JavaScript need to run inside dae.

Version mapping follows [Sparkle](https://github.com/kokoryh/Sparkle/blob/a4e25fb8befb8e91d20b131e92b5396507fc6b7a/src/script/bilibili/protobuf/handler.ts#L158),
and resources are pinned to [Chronos commit 69a8996](https://github.com/kokoryh/chronos/tree/69a8996b1f1311b606021e3f194b0390280ab618).
Known MD5 values match exactly; unknown versions follow the upstream approach and select the universal, HD or international resource by User-Agent.
An unknown MD5 does not mean model recognition failed; it means there is no exact version mapping and the fallback resource has been written into the response, but its compatibility with the current client has not been verified.
Logs use `selection=edition_fallback compatibility=unverified` and also show `original_md5`, the target `chronos` and `edition`.
Each instance keeps the most recent 64 MD5/edition-branch combinations; the first occurrence of a combination is logged at **warn**, repeated rewrites only at **debug**, and counting restarts after a reload.
For example, `e69d438bd71f425ec90b347b8ee720a5` has no verified exact mapping yet; it still falls back by client edition branch and is not marked as known compatible.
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

Changes are merged and saved in the background every second; a normal shutdown performs the final write after draining requests, and an empty cache deletes the file. Account changes, explicit clears, expiry and capacity eviction are reflected in later snapshots. An abrupt termination can lose recent unsaved updates, including logouts; save failures at runtime are retried and reported in status and logs. A failed final save is likewise only recorded as a diagnostic and does not block dae shutdown or reload. Restoration happens in the activated worker or on the first request and reads the final state after the old instance closes; a failed or abandoned configuration preparation does not rewrite the Cookie file. A file that fails to read, is corrupt or has an unknown version is not used as login credentials; memory and explicit configuration remain in use, and the next successful save overwrites or clears the old snapshot, so a logout made while restoration was failing is not overwritten by the old login state.

Setting `persist_cookie: false` captures in memory only, while `capture_cookie: false` disables both capture and its persistent restoration; neither reads or writes an existing Cookie file, and re-enabling still judges validity by the original time. Calling the factory returned by `Configure` directly without providing `Services.Storage` also uses memory. To clear existing disk state, delete the file above after disabling the instance.

Only `SESSDATA`, `bili_jct`, `DedeUserID`, `DedeUserID__ckMd5`, `buvid3` and `buvid4` are kept. Cookies are sent only to fixed Bilibili APIs; the subtitle and audio CDNs receive no Cookies, the ad recognition model receives only the title, duration, subtitles and its own API key, and with ASR enabled the transcription service receives the audio and its separate transcription key. The runtime client uses no `Cookie jar` and does not follow redirects automatically. Set `capture_cookie: false` to use only explicit credentials.

Login credentials are selected in this order: a nonempty `SESSDATA` in the current request → the login cache for the same source IP → login credentials in `cookie` / `cookie_env`. Requests carrying only device fields such as `buvid3` neither overwrite the login cache nor shadow fallback credentials; each source's Cookies are selected as a whole set, without splicing account fields together. An explicitly empty `SESSDATA`, an empty `DedeUserID` or a `DedeUserID` inconsistent with the cache clears the old login cache; when the cache has no account identifier and a new request carries one, the plugin also waits for login credentials again. A new request carrying a nonempty `SESSDATA` replaces the cache entirely. Without a source IP, captured values are used only for the current request and are not shared through the cache. A recognition task uses the credentials selected when it was queued and does not switch accounts while running.

The `Cookies` line in `status` shows whether automatic capture is on, whether login credentials are configured, the number of unexpired login cache entries, and cumulative counts of credentials selected from the request, the cache and the configuration, and of missing credentials; it also shows the number of invalidations caused by expiry removal, account changes or explicit clearing. `persistence` indicates that persistence is attached, `restored` is the number of logins restored by this instance, `pending` indicates unsaved changes, and `errors` is the number of restore/save failures. Statistics reset when the instance is rebuilt; selection counts measure requests passing through the plugin, not recognition tasks; the presence of `SESSDATA` does not mean the server has verified it as valid. The statistics contain no Cookie values or client addresses.

**MITM can only obtain Cookies that requests actually carry.** The App's gRPC login metadata/access token cannot be used directly as a web `SESSDATA`. If a usable subtitle URL returned to the App has already been observed, the subtitles can be downloaded directly; otherwise `cookie_env` may be needed, or Bilibili can be visited in a logged-in browser on the same source device. Without ASR, missing subtitles or an expired login keep the original danmaku; with ASR enabled, audio transcription can be attempted. When the API requires a new WBI signature or requests are rate-limited, the original danmaku is still kept, and the log records the specific reason.

Intervals returned by the model must be valid numbers within the current part's duration; overlapping intervals are merged. Airborne actions are added only to the 6-minute danmaku segments overlapping the ad, use the real CID, and avoid duplicating an existing action with the same target in the same response; while no valid instruction for the same ad has been returned in an earlier segment, the catch-up opportunity in later segments is kept. The model may misjudge; automatic skipping is performed on the client by the Chronos resources described above.

## Support scope and verification

Currently supported are regular video requests (`type=1`) to `bilibili.community.service.dm.v1.DM/DmSegMobile` on `grpc.biliapi.net` / `app.bilibili.com`, including single-message gRPC, HTTP/gRPC gzip, and preservation of unknown fields and trailers. Responses with a nonzero `DmSegMobileReply.state` or ambiguous field encoding are not injected, respecting the server's state of disabled danmaku. Unrecognized encodings and corrupt or over-limit messages pass through unchanged. The request snapshot limit is 64 KiB, the response and decompressed message limit is 4 MiB, and the model subtitle input limit is 256 KiB; exceeding a limit never truncates the input and then claims recognition is complete.

Local recognition prefers existing Bilibili subtitles, with OpenAI Whisper-compatible or Cloudflare Workers AI transcription configurable as a fallback; cloud hits can directly use upstream cached recognition results from subtitles or audio. There is no web player skipping or HTTP/3 decryption, and enhancements of the original sgmodule such as home-page cleanup are not included. When stacked with other rewriting plugins on the same request, the host's configuration order applies; enabling only one set of airborne injection logic is recommended.

Offline tests cover asynchronous recognition, caching, cancellation, credential isolation, D1 cache reads/writes and error fallback, Chronos version mapping, automatic-skip markers and gRPC rewriting without using real accounts or paid models; end-to-end verification with real iOS/Android Apps is not yet complete.

## Logs and status

`global.log_level: info` is enough to see queueing, start, fetching video info, checking/downloading subtitles, calling the model, completion and airborne injection.
Messages describe an action or result, and the host provides the `plugin_instance` field to identify the instance; progress uses verbs and does not print internal names such as `video_metadata` directly.
Logs keep `bvid`, `cid` and the `title` once obtained; `aid` is used instead when the BV cannot be obtained. `attempt` is shown only on retries.
The start message shows `task_timeout` (the time budget for the whole recognition); progress logs show `elapsed` accumulated since the task started (such as `853ms`, `12.5s`), and completion or failure also shows `step_elapsed` for the last step.
Success shows the number of ad intervals and `ranges=01:23–01:45,05:10–05:30`; when there are no ads it shows `no ads found`.
Model call logs use `source=<configured model name>`; completion or failure prefers the model name returned by the API and falls back to the configured value when the API provides no valid name.
Cloud hits still show `source=cloud model=<recorded model name>`. In JSON status, `source` still denotes the `model`/`cloud` source category and `model` holds the model name; cloud writeback also uses the name recorded for this recognition.
When the name returned by the API differs from the requested configured name, result logs also show `requested_model`, making it easy to confirm what a model alias actually resolved to. When a cloud cache miss or query failure falls through to local recognition, the `configured_model` used next is logged explicitly.
Cloud cache writeback logs its start and its completion/failure separately, with its own `write_elapsed` duration that is not mixed with recognition time.
For example, `plugin_instance=bilijump msg="recognition completed; no ads found" source=provider/model-2026-09 ads=0 elapsed=21.37s` means the model returned an empty ad list; it cannot be taken as proof that the video contains no ads.
Intervals use the original video timeline; fractional values show at most milliseconds, and times over one hour use `H:MM:SS`.
A normal no-subtitle skip has no `error` or `ads=0`; Cookie problems state directly that credentials need to be supplied or updated next.
Error logs show the failing `service` and the original status code or error description, and provide a `hint` for authentication failures, rate limiting, rejected requests, connection failures and similar errors.
The JSON `reason` directly distinguishes `verification_required` (the API requires verification), `request_rejected` (the request was rejected), `subtitle_auth` (subtitle URL authentication failed) and `model_auth` (model authentication failed); diagnostics do not rely on matching error message text.
For example, HTTP 412 while fetching video info means the failure occurred in the Bilibili API request stage; the rejection reason is not guessed from it, nor is it recorded as a model call failure.
Retryable errors show both `retry_after` and `retry_at`; after expiry the plugin still waits for a new matching request and does not retry automatically.
Internal `event`, `stage` and `state` are no longer printed one by one; detailed task status is still available through `status --json`.

For example, progress and result for one video (log prefix and title omitted):

```text
plugin_instance=bilijump msg="fetching video info" bvid=BV1ni8s6SEkv cid=41178828342
plugin_instance=bilijump msg="checking subtitle availability" bvid=BV1ni8s6SEkv cid=41178828342
plugin_instance=bilijump msg="no subtitles available; recognition skipped" bvid=BV1ni8s6SEkv cid=41178828342 elapsed=853ms
```

Even if the video info request fails, the BV can still be derived from a valid AID; logs do not output Cookies, API keys, subtitle text or URLs with parameters.

With ASR enabled, missing or unavailable subtitles first try the audio fallback above; the no-subtitle and Cookie states below mean the task ultimately did not complete recognition.

- `no_subtitle`: when login/subtitle access conditions are clear and the subtitle list is empty, or a valid subtitle track has no text, a normal skip is logged at **info**. The model is not called, and nothing counts as a failure or retry.
- `missing_cookie`: no usable `SESSDATA`, so it cannot be determined whether subtitles are hidden by login conditions; a **warn** suggests configuring `cookie_env` or capturing a login Cookie. Device Cookies such as buvid alone do not count as a provided login Cookie.
- `invalid_cookie`: `SESSDATA` was provided but the API still explicitly requires login; a **warn** suggests updating credentials.
- An empty response without login/access evidence is not inferred as no subtitles; specific errors such as `subtitle_unavailable` are kept. When the full video identity (AID/CID) and access evidence are present, the API may omit the entire `subtitle` object as documented, which is recorded as `no_subtitle`; an incomplete `subtitle: {}` is still treated as an invalid response.
- HTTP 412, 429, 5xx, connection errors and timeouts count as failures and enter `retry_wait`; logs give the actual error, `retry_after` and a note that a new request can retry after the backoff ends. 412 does not mean no subtitles or a missing Cookie.
- Other errors, such as model authentication failures and invalid responses, are `failed`. Logs do not output Cookies, API keys, subtitle text or URLs with parameters.

```sh
dae plugins status                             # Summary of all plugins
dae plugins status --json                       # Full report
dae plugins bilijump status                     # BV/CID, subtitle source, transcription model, state and ad intervals
dae plugins bilijump status --instance personal  # Filter by configured instance ID
dae plugins bilijump status --json               # Full task details; segments keep raw seconds
```

The top of status shows the ad recognition model and the time budget for the whole task, and `ASR:` shows the transcription service, model and its use as a fallback when no subtitles are available; it shows `disabled` when transcription is not configured. The table is aligned by display width, titles longer than 48 columns are truncated, and multiple ad intervals are shown on separate lines in the same cell.
The same BV/CID appears as one row in the table, and different CIDs (parts) are shown separately. When client addresses (including IPv4/IPv6) or Cookies differ,
recognition and caching still use separate request contexts, so a logged-out result does not suppress recognition after login. When multiple contexts exist, a `CONTEXTS` column is added,
and `Request contexts:` lists the state, elapsed time, subtitle source, transcription model and input cache hits of each of the video's contexts on one line.
The table prefers a running task, then a queued task, otherwise the most recent attempt; among tasks of the same kind, the most recently queued one is chosen.
The row's state, subtitle source, model, cache hit, ad intervals and elapsed time all belong to the same selected task; a missing title can be filled in from other contexts of the same video.
`Active:` and `Errors:` keep the running and error details of each context; numbers such as `[context 1/2]` follow the order in the current report and may change after a refresh.
For example, when the same video gets `no_subtitle` and `awaiting request` in different contexts, both results are kept; this does not mean that all clients have no subtitles or all encountered failures.
`Current` at the top still counts actual task entries, so it may differ from the number of merged table rows.
`MODEL` shows the model name being requested or actually returned; a `success/cloud` row shows the model name from the cloud cache record, which does not mean this machine called it.
`MODEL` as `-` means there is no model information for this attempt, for example because the model has not been called yet or a disk cache that stores only intervals was used. Model names longer than 32 columns are truncated; active/error details and JSON keep the full name.
`SUBTITLES` shows the subtitle source currently being fetched or already used: `bilibili` is existing Bilibili subtitles, `openai` / `cloudflare` is audio transcription, with the transcription model on the next line. `memory cache` means this attempt reused cached subtitle input without downloading or transcribing again. It shows `not needed` when the cloud cache returns ad intervals directly, and `-` when subtitle processing has not started or the source is unknown; disk results do not infer the subtitle source from the current configuration. Transcription model names longer than 32 columns are elided; active/error details, multi-context details and JSON keep the full name.
`ADS` as `none` means success with no ads, and `-` means there is no successful result yet. The running stage is shown directly in the `STATE` column of the same row:
`fetching video info`, `checking subtitles`, `downloading subtitles`, `fetching audio info`, `downloading audio`, `transcribing audio`,
`using cached transcript`, `calling model` or `checking cloud cache`; retries show the attempt number such as `(#2)`.
`ELAPSED` is the elapsed time of the whole task; the `Active:` section additionally shows the current step, that step's elapsed time, the total elapsed time, the subtitle source and the full transcription and ad recognition model names.

`Danmaku:` shows, per video/request context, the returned segment numbers and the boundary up to which segments have returned contiguously from the first one; when there are gaps, it also lists the furthest observed boundary. For example, when only segments 1 and 3 have been observed, the contiguous boundary is `06:00` and the furthest boundary is `18:00`; the second segment is not assumed to have returned. This section explicitly marks client playback and caching as unknown, and shows for each ad the next catch-up opportunity or a notice that it cannot be updated. `cue returned` only means a response already contains the action; `best-effort cue returned` means the action starts only from a later segment and no corresponding action was observed for the earlier part of the ad. The same ad with the same catch-up state is not warned about again on every request; a new catch-up boundary or a cannot-update state updates the notice and does not count as a model recognition failure. Videos that hit the disk cache also show segment details after a new danmaku request, while the unsaved model and recognition time remain `-`.

JSON `tasks[].danmaku` (also in `contexts[]` with multiple contexts) provides `returned_segments`, `closed_segments`, `contiguous_through`, `furthest_through`, `last_response_at` and per-ad suggestions in `ads`; boundaries and `cue_at` are in seconds. Suggestion states are `awaiting_segment`, `late_partial`, `late_unrecoverable`, `cue_returned` or `continuation_returned`. Injection logs add `continuation_cues`, counting the actions added at segment starts in this response, which still does not represent the actual number of skips.

`retry cooldown` means the cooldown is still running, and `awaiting request` means the cooldown has ended and a new matching request is awaited.
Error details are separated from the table by a blank line and shown in a separate `Errors:` section: the video BV/CID on its own line, and the next line describing the failed action and reason;
videos are separated by blank lines, without leading indentation. No-subtitle results show the state only once without an extra error description; failures and Cookie problems keep detailed reasons.
Error details show the relevant model, or explicitly show `Model: not called` when the failure happened before the ad recognition model call. `Subtitles:` shows the task's subtitle source, transcription model and input cache hit status, followed by checks to perform and retry conditions. Cloud cache writeback failures are described separately, and successful local recognition results remain usable.
`--json` keeps the full title, AID, stage, attempt count, reason and `segments: [{"start_time": 83, "end_time": 105}]` (in seconds), and provides `requested_model`, `stage_started_at`, `stage_elapsed_ms`, `configured_model` and `task_timeout_ms`.

The top-level JSON `transcription` provides `enabled`, `provider` and `model`; `tasks[]` and multi-context `contexts[]` provide `transcript_source` (`bilibili` / `openai` / `cloudflare`), `transcription_model` and, on a hit, `transcript_cached: true`. The configuration summary indicates whether transcription is available, and task fields indicate the processing path actually chosen for that attempt; whether a transcription request has already been sent must be judged together with `stage`, not inferred from the configuration summary or from the model name during the download stage.

The command queries the running daemon through the local `/var/run/dae.sock`; it does not need `api_port` and does not start recognition tasks.
Status includes all videos with queued/running tasks and up to 20 recently completed videos, merging the same BV/CID before applying the display limit;
full task snapshots of multiple contexts are kept in JSON `tasks[].contexts[]`, where the first entry corresponds to the task selected for the table and only the title may be filled in for the table.
A single context does not repeat `contexts`. BV/CID/title appear in local logs and status,
while client IPs, Cookies, keys and subtitle URLs never enter the report. The recognition result `cache_file` stores only hashed keys, ad intervals and expiry times; login state is stored separately in the instance-specific `cookies.json` described above.

`queued`, `running`, `cached`, `retry_wait`, `failed`, `no_subtitle`, `missing_cookie`,
and `invalid_cookie` are counts of current in-memory entries. `cached` includes empty ad lists successfully returned by the model.
`totals` accumulate from instance start and reset after a reload: `started` is the number of actual starts, `succeeded` the number of successes,
`failed` the number of failed attempts, `retries` increases only when a subsequent retry after a failure actually starts, and `injected` is the number of airborne actions written into responses;
no-subtitle results and the two kinds of Cookie problems are counted separately and not mixed into `failed`/`retries`.
The text summary shows cumulative failures as `failed_attempts` and written actions as `cues_added`, to distinguish them from the current number of `failed` entries and from the number of actual client skips. Attempts that enter `retry_wait` after a failure still count as cumulative failures, so a current `failed=0` and cumulative failures above 0 can hold at the same time.

The plugin has no timed retry loop: after `retry_wait` expires, it still waits for the next matching request before retrying, so "waiting to retry" does not mean
"retrying". Other finished results suppress duplicate tasks within `cache_ttl`; new credentials create a separate context, and a newly observed
usable subtitle URL can immediately resume a task whose subtitle discovery failed. After cache capacity limits or eviction, in-memory entries and task history disappear.

Check `started`/the current stage first, then `succeeded` and `injected`: only when recognition succeeds with ads found and the client subsequently
requests the corresponding segment can airborne actions appear. With `wait_timeout: 0s`, danmaku already returned still cannot be updated.

The implementation entry point is [`setup.go`](../setup.go), commands are in [`command.go`](../command.go), and build steps are in the [README](../README.md).

See the [API review notes](api-review.md) for interface fields, version limits and pending improvements.
