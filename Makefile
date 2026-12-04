# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>
GO ?= go
CGO_ENABLED ?= 1
TEST_ARGS ?=
FUZZTIME ?= 10s
FUZZ_PARALLEL ?= 4
export CGO_ENABLED

.PHONY: test test-race vet fmt fmt-check check fuzz
test:
	$(GO) test $(TEST_ARGS) ./...

test-race:
	$(GO) test -race $(TEST_ARGS) ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

fmt-check:
	@files="$$(gofmt -l .)" || exit 1; \
	if test -n "$$files"; then printf '%s\n' "$$files"; exit 1; fi

# Race-enabled tests include the ordinary suite and fuzz seed regressions.
check: fmt-check vet test-race

fuzz:
	@for target in biliwire/FuzzDanmakuPreservation biliwire/FuzzDanmakuWindow biliwire/FuzzAdvertisementChapters engine/FuzzAdvertisementTimeline engine/FuzzCueSegmentBounds engine/FuzzCueWindowBounds; do \
		$(GO) test -run='^$$' -fuzz="^$${target#*/}$$" -fuzztime=$(FUZZTIME) -parallel=$(FUZZ_PARALLEL) ./internal/$${target%/*} || exit 1; \
	done
