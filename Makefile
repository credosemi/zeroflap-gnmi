BINARY := zf-gnmi
PKG := ./cmd/zf-gnmi
CTL := zfctl
CTL_PKG := ./cmd/zfctl
GOARCH ?= amd64
# zf-gnmi's release version: the VERSION file, bumped by hand. Independent of
# git tags. Reported by `zf-gnmi -version` and the credo:/system/version leaf.
VERSION ?= $(shell tr -d '\r\n' < VERSION)
LDFLAGS := -s -w -X main.version=$(VERSION)
DIST := $(BINARY)-$(VERSION)-linux-$(GOARCH)

# Build fully static Linux binaries suitable for dropping onto a switch.
.PHONY: build
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) \
		go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-$(GOARCH) $(PKG)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) \
		go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(CTL)-linux-$(GOARCH) $(CTL_PKG)

# Build zfctl for an operator's Windows machine: dist/zfctl-windows-<arch>.exe.
# Only the client: zf-gnmi runs on the switch.
.PHONY: zfctl-windows
zfctl-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=$(GOARCH) \
		go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(CTL)-windows-$(GOARCH).exe $(CTL_PKG)

# The release tarball, dist/zf-gnmi-<version>-linux-<arch>.tar.gz: both binaries
# plus the systemd unit, the EOS run.sh and the commented config.yaml, in one
# folder. Text files lose any CRLF a Windows checkout gave them, since they run
# or are read on the switch.
.PHONY: dist
dist: build
	rm -rf dist/$(DIST) dist/$(DIST).tar.gz
	mkdir -p dist/$(DIST)
	cp dist/$(BINARY)-linux-$(GOARCH) dist/$(DIST)/$(BINARY)
	cp dist/$(CTL)-linux-$(GOARCH) dist/$(DIST)/$(CTL)
	tr -d '\r' < deploy/zf-gnmi.service > dist/$(DIST)/zf-gnmi.service
	tr -d '\r' < deploy/eos/run.sh > dist/$(DIST)/run.sh
	tr -d '\r' < deploy/zf-gnmi-data/config.yaml > dist/$(DIST)/config.yaml
	chmod 755 dist/$(DIST)/$(BINARY) dist/$(DIST)/$(CTL) dist/$(DIST)/run.sh
	chmod 644 dist/$(DIST)/zf-gnmi.service dist/$(DIST)/config.yaml
	tar -C dist -czf dist/$(DIST).tar.gz $(DIST)
	@echo "dist/$(DIST).tar.gz"

.PHONY: tidy
tidy:
	go mod tidy

# Build native binaries plus both simulators for local, hardware-free testing:
# mlxreg-sim (run zf-gnmi with -mlxreg-bin) and zf-gnmi-simsysfs, a
# zf-gnmi whose sysfs transport talks to fake modules (run with -access sysfs).
.PHONY: sim
sim:
	go build -trimpath -ldflags="$(LDFLAGS)" -o dist/zf-gnmi ./cmd/zf-gnmi
	go build -trimpath -ldflags="$(LDFLAGS)" -o dist/zfctl ./cmd/zfctl
	go build -trimpath -ldflags="-s -w" -o dist/mlxreg-sim ./cmd/mlxreg-sim
	go build -trimpath -ldflags="$(LDFLAGS)" -tags simsysfs -o dist/zf-gnmi-simsysfs ./cmd/zf-gnmi

.PHONY: vet
vet: check-prod-deps
	go vet ./...
	go vet -tags simsysfs ./...

# The fake modules must only reach zf-gnmi through the simsysfs build tag.
.PHONY: check-prod-deps
check-prod-deps:
	@if go list -deps $(PKG) | grep -q '/internal/fakemodule$$'; then \
		echo "error: production build of $(PKG) includes internal/fakemodule" >&2; exit 1; fi
	@go list -tags simsysfs -deps $(PKG) | grep -q '/internal/fakemodule$$' || \
		{ echo "error: simsysfs build of $(PKG) does not include internal/fakemodule" >&2; exit 1; }

# Run the unit and simulator-backed integration tests. The e2e suite runs twice:
# against the mlxreg transport (mlxreg-sim) and the sysfs transport (simsysfs).
# It always reruns (-count=1): it builds the server at test time, so Go's test
# cache cannot see server changes and would replay a stale pass.
NON_E2E = $(shell go list ./... | grep -v /internal/e2e)

.PHONY: test
test:
	go test $(NON_E2E)
	go test -count=1 ./internal/e2e/
	CREDO_E2E_TRANSPORT=sysfs go test -count=1 ./internal/e2e/

# Run the full suite under the race detector, both e2e transports.
.PHONY: test-race
test-race:
	go test -race -count=1 ./...
	CREDO_E2E_TRANSPORT=sysfs go test -race -count=1 ./internal/e2e/

# Produce a coverage profile and a per-function summary; writes coverage.html.
.PHONY: coverage
coverage:
	go test -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1
	go tool cover -html=coverage.out -o coverage.html
	@echo "coverage report: coverage.html"

.PHONY: clean
clean:
	rm -rf dist coverage.out coverage.html
