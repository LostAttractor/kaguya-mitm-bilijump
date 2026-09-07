# dae-mitm-bilijump

A standalone dae Go MITM plugin: it uses an LLM to recognize embedded ads in Bilibili subtitles and appends airborne actions to mobile danmaku. Recognition runs in the background by default, so regular danmaku does not wait for the model; segments already returned cannot be rewritten later. See the [usage guide](docs/configuration.md) for configuration and limitations.

Add `bilijump:example.com/dae-mitm-bilijump` to dae's `mitm_plugins.cfg`, then run `make` in the dae directory. See dae's `docs/en/user-guide/build-by-yourself.md` for local Go workspace and multi-plugin build steps. The module path and the dae `v0.0.0` dependency are local placeholders; replace them with the actual path and a compatible version when publishing.

Merge the [example configuration](examples/dae.conf) into the dae configuration, set the model, keys and client scope, and install the CA. Run the tests from the dae directory of a configured workspace:

```sh
GOWORK="$PWD/go.work" make -C ../dae-mitm-bilijump test
# Race detection: append TEST_ARGS=-race
```

The entry point is [setup.go](setup.go); [worker.go](worker.go) manages tasks, [recognize.go](recognize.go) calls the model, and [wire.go](wire.go) handles protobuf/gRPC. Tests use offline fixtures; end-to-end verification with the real App and online models is not yet complete.
