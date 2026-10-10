# dae-mitm-bilijump

A standalone dae Go MITM plugin: it queries shared Bilijump ad intervals and, on a miss, recognizes embedded ads from Bilibili subtitles, with optional audio transcription through an OpenAI Whisper-compatible API or Cloudflare Workers AI. It appends airborne actions to mobile danmaku and replaces Chronos resources to support automatic skipping on the client.

Recognition runs in the background by default, and danmaku responses do not wait for the model. Segments already returned cannot be rewritten later; later segments can receive a catch-up skip action while the ad has not ended. End-to-end compatibility with the real App still needs verification. See the [usage guide](docs/configuration.md) for configuration, caching, Cookie persistence and skipping limitations.

Add `bilijump:example.com/dae-mitm-bilijump` to dae's `plugins.cfg`, then run `make` in the dae directory. See dae's `docs/en/user-guide/build-by-yourself.md` for Go workspace and multi-plugin build steps. The module path and the dae `v0.0.0` dependency are development placeholders; replace them with the actual path and a compatible version when publishing.

Merge the [example configuration](examples/dae.conf) into the dae configuration, set the model, keys and client scope, and install the CA. The plugin goes in the top-level `plugins {}`, and `mitm {}` configures the certificate and client switches. `dae plugins bilijump status` shows the subtitle source, transcription model, cache hits, stage and ad intervals; `--json` provides full details.

After setting up a Go workspace containing dae and this plugin, run the offline tests in this project:

```sh
make test
make check                       # formatting, go vet, full race tests
make fuzz FUZZTIME=30s            # runs each target for 30 seconds
```

`make fmt` normalizes Go formatting; `TEST_ARGS` can pass test filters or coverage flags. Fuzz tests check protobuf raw-byte preservation, body memory release, ad intervals and millisecond rounding boundaries; failing inputs are saved by Go in `testdata/fuzz` for reproduction.

| Responsibility | Entry point |
| --- | --- |
| Host interface, configuration and lifecycle | [bilijump.go](bilijump.go), [config.go](config.go) |
| Request capture and protocol reading/writing | [http.go](http.go), [grpc.go](grpc.go), [wire.go](wire.go) |
| Task scheduling and recognition flow | [worker.go](worker.go), [task.go](task.go), [recognize.go](recognize.go) |
| Subtitle, audio and model APIs | [subtitle.go](subtitle.go), [audio.go](audio.go), [asr.go](asr.go), [model.go](model.go) |
| Ad result and subtitle input caches | [cache.go](cache.go), [cloud.go](cloud.go), [transcript_cache.go](transcript_cache.go) |
| Login selection and persistence | [cookie.go](cookie.go), [cookie_storage.go](cookie_storage.go) |
| Danmaku delivery and client resources | [danmaku.go](danmaku.go), [danmaku_message.go](danmaku_message.go), [chronos.go](chronos.go) |
| Status snapshots, text rendering and commands | [status.go](status.go), [status_text.go](status_text.go), [command.go](command.go) |

External responses are validated at protocol/API entry points, and internal flows use validated data; configuration is validated once in `Configure`. Tests use offline fixtures and do not call real accounts or paid models.
