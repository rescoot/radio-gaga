VERSION := $(shell git describe --always --tags --dirty=-$(shell hostname)-$(shell date -u +%Y%m%d-%H%M%S))
# Certificate verification never runs at a time before this (see README).
# Reproducible: SOURCE_DATE_EPOCH, else the HEAD commit time.
BUILD_EPOCH := $(or $(SOURCE_DATE_EPOCH),$(shell git log -1 --format=%ct 2>/dev/null),$(shell date +%s))
LDFLAGS := -X main.version=$(VERSION) -X radio-gaga/internal/client.buildEpoch=$(BUILD_EPOCH)
BUILDFLAGS := -tags netgo,osusergo
MAIN_PATH := ./cmd/radio-gaga
OUTPUT_NAME := radio-gaga

# ARM cross-compile (armhf / ARMv7 hard-float). Pure-Go build — journal upload
# now shells out to journalctl instead of linking libsystemd, so we don't need
# cgo and the resulting binary has no glibc dependency.
ARM_ENV := GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0

.PHONY: build amd64 arm arm-debug dist clean install

dev: build
build:
	go build -ldflags "$(LDFLAGS)" -o $(OUTPUT_NAME) $(MAIN_PATH)

amd64:
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" $(BUILDFLAGS) -o $(OUTPUT_NAME)-amd64 $(MAIN_PATH)

arm:
	$(ARM_ENV) go build -ldflags "$(LDFLAGS)" $(BUILDFLAGS) -o $(OUTPUT_NAME)-arm $(MAIN_PATH)

dist:
	$(ARM_ENV) go build -ldflags "$(LDFLAGS) -s -w" $(BUILDFLAGS) -o $(OUTPUT_NAME)-arm-dist $(MAIN_PATH)

arm-debug:
	$(ARM_ENV) go build -ldflags "$(LDFLAGS)" -gcflags="all=-N -l" $(BUILDFLAGS) -o $(OUTPUT_NAME)-arm-debug $(MAIN_PATH)

clean:
	rm -f $(OUTPUT_NAME) $(OUTPUT_NAME)-amd64 $(OUTPUT_NAME)-arm $(OUTPUT_NAME)-arm-dist $(OUTPUT_NAME)-arm-debug