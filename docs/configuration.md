# Bilijump Native Go Example Plugin

`bilijump` passes Bilibili video subtitles to an LLM to recognize embedded ads, then appends `airborne` actions to mobile danmaku responses. It implements the public interface of `github.com/daeuniverse/dae/component/mitm/plugin` directly and demonstrates the combination of background tasks, per-video deduplication, client credential isolation, caching and protobuf middleware.

The recognition flow follows the [Bilijump browser extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js), and the danmaku fields and actions follow the [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js) at the same revision. This plugin uses its own task queue, recognition prompt and local cache, and does not require loading the sgmodule.

The mobile metadata fields have also been checked against [bilireq's protobuf definitions](https://github.com/SK-415/bilireq/blob/4151478d2765eebe8d91280685b462bdab56e9ea/bilireq/grpc/protos/bilibili/community/service/dm/v1/dm.proto). These are community implementations of the client protocol and need re-verification as the Bilibili client changes.

## Configuration

First install and trust the certificate following `docs/zh/configuration/mitm-certificate.md` in the dae source, then merge the following into your configuration. API keys are provided through the dae **process environment**; when running as a system service, set them in the service environment, not only in an interactive terminal.

See [examples/dae.conf](../examples/dae.conf) for the full configuration, including model parameters, task budgets, cache and Cookie settings.

`api_url` is the full Chat Completions URL; the plugin does not append a path. HTTPS services and self-configured local HTTP models are supported. Requests use `model`, `messages` and `stream: false`; the response is read from `choices[0].message.content`. `api_key` can replace `api_key_env`, and `cookie` can replace `cookie_env`; the same secret cannot be configured from both sources. Local models without authentication can omit the API key.

`task_timeout` covers the whole task, including video info, subtitles and model calls; the maximum is 10 minutes. `workers` is 1–16; `queue_size` is 1–1024; `cache_entries` is at least their sum and at most 8192. The cache TTL is at most 30 days; the failure retry interval is at least 1 second and no longer than the cache TTL. When the queue is full, the current danmaku is returned as usual, and later requests can try to enqueue again.

`wait_timeout` and `task_timeout` are both business settings of `mitm.bilijump`. The host does not know about these two parameters; the Surge plugin's `script_timeout` and the sgmodule script `timeout` control the JS execution budget and are unrelated to the background recognition and response waiting here.

A relative `cache_file` is resolved against `DAE_LOCATION_CACHE`. The file is replaced atomically, has permissions `0600`, and stores only hashed keys, ad intervals and expiry times; it does not store Cookies, API keys or subtitles. Different instances should use different files. After the model, endpoint, recognition prompt, client source or Cookie changes, results from the old context are not reused. Successful empty ad lists are cached too; failures only back off briefly in memory and must not be treated as "no ads". A reload cancels old tasks, and the new instance can read successful results already saved.

## How danmaku loads when the model is slow

With the default `wait_timeout: 0s`:

1. The current AID/CID is taken from a mobile `PlayView` / `PlayViewUnite` playback-info request, and the task is enqueued early; if these endpoints are not hit, the danmaku request triggers it. Only the required video identifiers and usable Cookies are copied, and the same video under the same client and credentials shares one task.
2. The upstream is requested normally and regular danmaku is returned without waiting for the model. The background work uses the runtime HTTP client provided by the host, follows dae outbound routing, and is limited by a separate task budget.
3. After recognition completes, danmaku segments in later requests can read the cache and receive airborne actions. Original danmaku and unknown protobuf fields are preserved.

**Danmaku segments already returned to the client cannot be rewritten later.** The client may preload several segments, so the first playback may miss early ads, or even all ads in that playback; the results take effect only when those segments are requested again or the video is replayed. This plugin has no active refresh channel inside the player and does not control the playback time of a browser `<video>`.

To make the first danmaku response carry results when possible, set a bounded duration such as `wait_timeout: 20s`, no greater than `task_timeout`. This budget starts when the current danmaku request enters the plugin and includes the wait for upstream response headers; it only waits for the shared task of the current video. On timeout, a full queue or recognition failure, the original response is returned. Waiting delays this danmaku response but does not block the video media stream or other requests; the client's own shorter timeouts still apply. Canceling one request only ends that request's wait; the background task keeps serving other requests and the cache.

When successful subtitle metadata from mobile `DmView` or web `/x/player/wbi/v2` or `/x/player/v2` is observed, the task is enqueued early and reuses the subtitle URLs in it. These responses do not wait for the model. Subtitle URLs arriving later can be supplied to an already queued task; if the anonymous web subtitle query fails, newly arriving App subtitle metadata can also resume recognition, still with only one model call and without waiting for the failure backoff to expire. Playback-info prewarming, metadata reuse and the persistent cache improve first-round timing, but cannot guarantee that the model finishes before the client preloads.

## Cookies and recognition limits

The plugin captures request Cookies that actually pass through MITM on `api.bilibili.com`, `app.bilibili.com`, `www.bilibili.com` and `grpc.biliapi.net`. They are isolated by the client source IP seen by dae; at most 256 sources are kept in memory, and entries are invalidated after 1 hour without updates; a changed source IP requires capturing again. Multiple users sharing one source IP cannot be told apart, so IP isolation must not be understood as user authentication; when a fixed account is needed, disable automatic capture, use explicit credentials and restrict the host's client scope.

Only `SESSDATA`, `bili_jct`, `DedeUserID`, `DedeUserID__ckMd5`, `buvid3` and `buvid4` are kept. Cookies are sent only to fixed Bilibili APIs; the subtitle CDN receives no Cookies, and the model receives only the title, duration, subtitles and its own API key. The runtime client uses no `Cookie jar` and does not follow redirects automatically. Set `capture_cookie: false` to use only explicit credentials.

**MITM can only obtain Cookies that requests actually carry.** The App's gRPC login metadata/access token cannot be used directly as a web `SESSDATA`. If a usable subtitle URL returned to the App has already been observed, the subtitles can be downloaded directly; otherwise `cookie_env` may be needed, or Bilibili can be visited in a logged-in browser on the same source device. When there are no subtitles, the login has expired, the API requires a new WBI signature, or requests are rate-limited, the original danmaku is kept and a failure reason without credentials is logged.

Intervals returned by the model must be valid numbers within the current part's duration; overlapping intervals are merged. Airborne actions are added only to the 6-minute danmaku segment they belong to, use the real CID, and avoid duplicating an existing action with the same target. The model may misjudge; how airborne cues and skips actually behave depends on the mobile client's support for `airborne`.

## Support scope and verification

Currently supported are regular video requests (`type=1`) to `bilibili.community.service.dm.v1.DM/DmSegMobile` on `grpc.biliapi.net` / `app.bilibili.com`, including single-message gRPC, HTTP/gRPC gzip, and preservation of unknown fields and trailers. Unrecognized encodings and corrupt or over-limit messages pass through unchanged. The request snapshot limit is 64 KiB, the response and decompressed message limit is 4 MiB, and the model subtitle input limit is 256 KiB; exceeding a limit never truncates the input and then claims recognition is complete.

Recognition currently uses existing Bilibili subtitles. There is no audio download/ASR, cloud public database read/write, web player skipping or HTTP/3 decryption, and enhancements of the original sgmodule such as home-page cleanup are not included. When stacked with other rewriting plugins on the same request, the host's configuration order applies; enabling only one set of airborne injection logic is recommended.

Offline tests cover asynchronous recognition, caching, cancellation, credential isolation and gRPC rewriting without using real accounts or paid models; end-to-end verification with real iOS/Android Apps is not yet complete.

The entry point is [`setup.go`](../setup.go); see the [README](../README.md) for build steps. The status API's `details` provides `queued` (queued), `pending` (queued and running), `cached` (valid successful results) and `retry` (failed results still in backoff); it contains no video identifiers, Cookies or API keys.
