# Changelog

## [0.4.0](https://github.com/fireharp/pace/compare/v0.3.2...v0.4.0) (2026-12-16)


### Features

* run queued jobs from PaceBar and allow one small job during warning pressure ([#11](https://github.com/fireharp/pace/issues/11)) ([1355327](https://github.com/fireharp/pace/commit/13553278df6a5fc9481f66f1266082c18e0496d1))

## [0.3.2](https://github.com/fireharp/pace/compare/v0.3.1...v0.3.2) (2026-12-15)


### Bug Fixes

* Prioritize large, fast-growing process groups when macOS reports low swap ([c2df407](https://github.com/fireharp/pace/commit/c2df407492bfa6eaa945230c6044e60cc84baecb))
* Give compressed memory time to drain before targeting other apps ([4b360b5](https://github.com/fireharp/pace/commit/4b360b5c3c1a91566a150bc8443cdd8d1cb4e8bf))

## [0.3.1](https://github.com/fireharp/pace/compare/v0.3.0...v0.3.1) (2026-12-03)


### Bug Fixes

* rank growing apps during critical macOS pressure ([c09c10f](https://github.com/fireharp/pace/commit/c09c10f049b0dde0172fdf8d09edbfecb29204b9))

## [0.3.0](https://github.com/fireharp/pace/compare/v0.2.1...v0.3.0) (2026-12-03)


### Features

* handle macOS memory exhaustion and export replayable incident briefs ([2cae143](https://github.com/fireharp/pace/commit/2cae143995f99835432661979f11cac6f53ae661))
* handle macOS memory exhaustion and export replayable incident briefs ([a8c5e99](https://github.com/fireharp/pace/commit/a8c5e996c9eedc462b522186b43edb0c17d31ba1))

## [0.2.1](https://github.com/fireharp/pace/compare/v0.2.0...v0.2.1) (2026-11-24)


### Bug Fixes

* generate a valid PaceBar login agent on macOS ([eca96bc](https://github.com/fireharp/pace/commit/eca96bcedc027162918096defd60460bce495f53))

## [0.2.0](https://github.com/fireharp/pace/compare/v0.1.0...v0.2.0) (2026-11-24)


### Features

* offer the PaceBar menu bar app during macOS installation ([eda3121](https://github.com/fireharp/pace/commit/eda312129b2292a67ec13e694ab6a50cf801dada))


### Bug Fixes

* offer standalone binaries and a copyable quick setup ([d25e65d](https://github.com/fireharp/pace/commit/d25e65db5b8549c0146fbf2e0d88e9ae5317b488))

## 0.1.0 (2026-11-24)


### Features

* distribute Pace under the MIT license ([55ad766](https://github.com/fireharp/pace/commit/55ad7668658cea7ed5229c43e26c9fa03e49bb20))
* govern agent workloads on macOS and Linux ([b1be744](https://github.com/fireharp/pace/commit/b1be74461dc349c8c01ea9d966775625b4fcb425))


### Bug Fixes

* preserve group signals when test workloads exit together ([ad14d4f](https://github.com/fireharp/pace/commit/ad14d4fe99852709b54b62977fa64d2f0f8cdbd5))
* reject numeric wildcard listeners consistently across platforms ([179588a](https://github.com/fireharp/pace/commit/179588aca5c6ab878afd8419f1bf3115dc90378a))
