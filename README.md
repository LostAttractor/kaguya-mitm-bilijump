# dae-mitm-bilijump

A standalone dae Go MITM plugin: it queries shared Bilijump ad intervals and, on a miss, recognizes embedded ads from Bilibili subtitles, with optional audio transcription through an OpenAI Whisper-compatible API or Cloudflare Workers AI. It appends airborne actions to mobile danmaku and replaces Chronos resources to support automatic skipping on the client.

Recognition runs in the background by default, and danmaku responses do not wait for the model; traditional fixed segments can be configured with a bounded wait through `wait_timeout`. The first rewritable segment table waits a bounded time for the cloud query so that a hit can be used directly. Segments already returned cannot be rewritten later; later segments can receive a catch-up skip action while the ad has not ended. End-to-end compatibility with the real App still needs verification. See the [usage guide](docs/configuration.md) for configuration, caching, Cookie persistence and skipping limitations.

Videos shorter than 120 seconds skip recognition. When ad intervals add up to 80% of the current video's duration, `该视频可能为广告视频，点击跳过` is shown and only a manual airborne skip is offered; while the duration is temporarily unknown, only manual skipping is offered as well. With a known duration, out-of-range intervals are strictly rejected; when late metadata makes existing intervals out of range, further delivery is paused rather than silently truncated. After a shared result is replaced, evicted, or revoked, the results held by old instances and in-flight requests are invalidated too; later requests are treated as misses and do not restore from old copies. Duration corrections to valid results do not extend the TTL. The rules apply to both model results and cached results; see [recognition and skipping policy](docs/configuration.md#recognition-and-skipping-policy).

Reload generations of the same logical instance share captured persistent Cookies and the completed results of a configured `cache_file`, so a logout or account switch arriving late on an old connection is visible immediately; configuration, tasks, and danmaku delivery records are not shared. Results keep their original completion and expiry times, and only records whose original validity period does not exceed the current generation's `cache_ttl` are reused; old ad cache entries without a completion time are discarded and queried or recognized again, without affecting Cookies. Shared results keep complete recent records within the largest `cache_entries` among active generations and a 4 MiB budget. Cookies and results each have an independent, bounded background maintenance path that attempts a merged save every second and retries on failure, and their final flushes do not serialize on each other; shutdown must still wait for synchronous I/O already in progress, and a hard deadline cannot be guaranteed. Abnormal exit or persistent disk failure can still lose updates not yet saved; see [cache configuration](docs/configuration.md#configuration) and [Cookie limits](docs/configuration.md#cookies-and-recognition-limits).

While recognition is not yet complete, [short danmaku windows](docs/configuration.md#short-danmaku-windows) are applied automatically to requests using `pull_mode=1/2`: fixed 15-second boundaries are inserted within the first `task_timeout` of the first-packet segment table, and later original boundaries are kept. When a local or cloud result is ready, the original table is kept. The client may still load ahead, so skipping ads on first playback is not guaranteed.

Add `bilijump:example.com/dae-mitm-bilijump` to dae's `plugins.cfg`, then run `make` in the dae directory. See dae's `docs/en/user-guide/build-by-yourself.md` for Go workspace and multi-plugin build steps. The module path and the dae `v0.0.0` dependency are development placeholders; replace them with the actual path and a compatible version when publishing.

Merge the [example configuration](examples/dae.conf) into the dae configuration, set the model, keys and client scope, and install the CA. The plugin goes in the top-level `plugins {}`, and `mitm {}` configures the certificate and client switches. `dae plugins bilijump status` shows the subtitle source, transcription model, cache hits, stage and ad intervals; `--json` provides full details.

After setting up a Go workspace containing dae and this plugin, run the offline tests in this project:

```sh
make test
make check                       # formatting, go vet, full race tests
make fuzz FUZZTIME=30s            # runs each target for 30 seconds
```

`make fmt` recursively normalizes Go formatting; `TEST_ARGS` can pass test filters or coverage flags. Fuzz tests check protobuf raw-byte preservation, short-window trimming, body memory release, ad intervals and millisecond rounding boundaries; failing inputs are saved by Go in the corresponding package's `testdata/fuzz` for reproduction.

| Directory / entry point | Responsibility |
| --- | --- |
| [bilijump.go](bilijump.go) | Public `Plugin`, `Configure` and `Commands`, keeping the host import path stable |
| [internal/engine](internal/engine) | Plugin configuration and lifecycle, task scheduling, subtitle / ASR / model requests, caches, delivery status and CLI |
| [internal/biliwire](internal/biliwire) | Bilibili protobuf, HTTP / gRPC encoding and decoding, and danmaku message reading/writing |
| [internal/timeline](internal/timeline) | Ad interval validation and merging, video duration and skip time calculation |
| [internal/session](internal/session) | Cookie selection, client isolation, expiry and persistence |
| [docs](docs), [examples](examples) | Usage guide and example configuration |

The root package only connects the host interface to `engine`; `engine` composes the three internal feature packages, and `biliwire` uses `timeline` to compute danmaku times. Feature packages do not depend on `engine`. Unit tests live in the same directory as their implementation, host integration tests for the public entry point are in the root directory, real-host integration tests for cross-generation state are in `internal/engine`, and shared cache fixtures are in `internal/engine/testdata`.

External responses are validated at protocol/API entry points, and internal flows use validated data; configuration is validated once in `Configure`. Tests use offline fixtures and do not call real accounts or paid models.
