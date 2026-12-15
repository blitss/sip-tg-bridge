GO_TAGS ?= soxr,with_opus_c,opus
.PHONY: all build-all build-bridge build-ntgcalls test check
all: build-bridge
build-all: build-bridge
build-ntgcalls: lib/.ready
lib/.ready: scripts/native.sh third_party/ntgcalls/ntgcalls.h
	sh scripts/native.sh
	cmp lib/ntgcalls.h third_party/ntgcalls/ntgcalls.h
	touch $@
build-bridge: build-ntgcalls
	go build -tags '$(GO_TAGS)' -o bin/sip-tg-bridge ./cmd/sip-tg-bridge
test: build-ntgcalls
	go test -race -tags '$(GO_TAGS)' ./...
check: test build-bridge
	go vet -tags '$(GO_TAGS)' ./...
	go mod verify
