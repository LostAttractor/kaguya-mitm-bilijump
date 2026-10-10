# dae-mitm-bilijump

A standalone dae Go MITM plugin: by default it first queries the upstream shared cloud cache; on a miss, it uses an LLM to recognize embedded ads in Bilibili subtitles, appends airborne actions to mobile danmaku, and replaces the client's Chronos resources to trigger automatic skipping. It reuses the App's playback/subtitle metadata to reduce extra API requests, and pauses consecutive queries after the API rejects them. Recognition runs in the background by default, so regular danmaku does not wait for results; segments already returned cannot be rewritten later, but when an ad extends into later segments and no earlier skip instruction has been returned, an instruction is added at the start of the segment. Logs and status report observed segments and catch-up opportunities after a missed start, without equating them with client caching or actual skips. The cloud cache uses the browser extension's default endpoint and public client credentials, and can be disabled explicitly or switched to a self-hosted endpoint; result writeback must be enabled separately. See the [usage guide](docs/configuration.md) for configuration and limitations.

Add `bilijump:example.com/dae-mitm-bilijump` to dae's `plugins.cfg`, then run `make` in the dae directory. See dae's `docs/en/user-guide/build-by-yourself.md` for Go workspace and multi-plugin build steps. The module path and the dae `v0.0.0` dependency are development placeholders; replace them with the actual path and a compatible version when publishing.

Plugin configuration lives in the top-level `plugins {}`; `mitm {}` only configures certificates and client switches. The public interface uses `github.com/daeuniverse/dae/component/plugin`, and HTTP handling implements the optional `plugin.HTTPPlugin`.

Optional [audio transcription](docs/configuration.md#audio-transcription-asr) supports OpenAI Whisper-compatible APIs and Cloudflare Workers AI: when subtitles are missing or restricted by login conditions, it fetches the audio, converts it into timestamped subtitles and then continues ad recognition. It is disabled by default, uses a separate key, and limits both audio size and task time.

Existing subtitles and transcription results enter a bounded in-memory cache, so retries after an LLM failure can reuse the text and video information directly, avoiding repeated downloads and transcription. The input cache is not written to disk and is cleared when the worker stops or the instance closes; its TTL and entry count follow `cache_ttl` and `cache_entries`.

Captured login Cookies are saved by default through the host's per-instance persistent storage and restored after reload or restart with their original validity period; `persist_cookie: false` switches to memory only. For paths, permissions, account isolation and status fields, see the [Cookie notes](docs/configuration.md#cookies-and-recognition-limits).

Merge the [example configuration](examples/dae.conf) into the dae configuration, set the model, keys and client scope, and install the CA. After setting up a Go workspace containing dae and this plugin, run the tests in this project's directory:

```sh
make test
# Race detection: append TEST_ARGS=-race
```

The compile-time entry point is `Plugin = plugin.Definition{Configure: Configure, Commands: Commands}`. Configuration is parsed and validated only once in `Configure`; the returned factory receives host services such as storage and the body budget and prepares instances. `dae plugins bilijump status` shows task BV IDs, subtitle source, transcription model, input cache hits, stages and results; `dae plugins status` summarizes all plugins.

The entry point is [setup.go](setup.go); [http.go](http.go) classifies and forwards requests, [worker.go](worker.go) schedules tasks, [task.go](task.go) manages completion state, and [recognize.go](recognize.go) chains video info, subtitles and model calls; [audio.go](audio.go) fetches audio, and [asr.go](asr.go) calls the transcription service. [grpc.go](grpc.go) unifies response validation and rewriting, [danmaku_message.go](danmaku_message.go) builds airborne actions, and [danmaku.go](danmaku.go) tracks returned segments and catch-up opportunities. Tests use offline fixtures; end-to-end verification with the real App and online models is not yet complete.

`cookieCache` in [cookie.go](cookie.go) independently manages login selection, expiry and status reporting; [cookie_storage.go](cookie_storage.go) manages restoration and snapshot writes. The Cookie cache uses its own lock, so new credentials can still be captured during disk writes; a snapshot only acknowledges the modification sequence number it corresponds to. The persistence timer loop reuses the instance worker, and after the host drains requests, `Close` performs the final save.

See the [API review notes](docs/api-review.md) for this round's protocol review, fixed issues and follow-up improvements.
