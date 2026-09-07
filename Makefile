# SPDX-License-Identifier: AGPL-3.0-only
TEST_ARGS ?=

.PHONY: test
test:
	CGO_ENABLED=1 go test $(TEST_ARGS) ./...
