# Every target here is a recipe, not a file. This MUST stay .PHONY (it read
# .PHONEY until 2026-07-28, which make treats as an ordinary target, leaving
# every rule below file-shadowable): build.sh generates PHP proto stubs into
# ./test/, and that directory silently turned `make test` into
# "make: 'test' is up to date" — a green run that executed no tests at all.
.PHONY: default all build buildrace get tools cli protos test testrace \
	integration-test quiet-integration-test test-all clean install

VERSION=`git describe --tags`
BUILD=`git rev-parse HEAD`
LDFLAGS=-ldflags "-X main.Version=${VERSION} -X main.Build=${BUILD}"

default: all

all: protos build cli

build: get
	 env GOOS=linux GOARCH=amd64 go build ${LDFLAGS} -v -o ./cmd/pulseha/bin/pulseha ./cmd/pulseha
buildrace: get
	 env GOOS=linux GOARCH=amd64 go build -race ${LDFLAGS} -v -o ./cmd/pulseha/bin/pulseha ./cmd/pulseha
get:
	 go mod download
# Installs the protoc plugins that `protos` needs on PATH. Run once, or after
# changing the protobuf/grpc versions — deliberately not a prerequisite of
# `build`: `go install pkg@ver` is module-agnostic and leaves go.mod alone,
# whereas the `go get -u` calls this replaces rewrote go.mod and go.sum on every
# single build. Keep the versions in step with .github/workflows/{dev,master}.yml
# — rpc/*.pb.go is generated rather than committed, so a skew between a
# developer and CI surfaces as differing generated code.
tools:
	 go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	 go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
cli: get
	 env GOOS=linux GOARCH=amd64 go build ${LDFLAGS} -v -o ./cmd/pulsectl/bin/pulsectl ./cmd/pulsectl
# Clears first: code left from a .proto that was since renamed or split declares
# everything in it a second time.
protos:
	 rm -f ./rpc/*.pb.go
	 protoc --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		./rpc/*.proto
# Per package. 300s for ./internal: internal/server alone runs ~105s under -race on
# a dev machine, much of it real waits (dials that time out, several servers in one
# test), and a CI runner is slower than that. The limit is there to end a hang, and
# must not be so close that load on a runner fails it.
#
# ./tests/unit/... is listed explicitly, and it is not redundant. The three
# trees above do not contain it, and `integration-test` below covers
# ./tests/integration/... only -- so from the day tests/unit was written until
# 2026-09-02 nothing in either workflow ran it. Fifteen tests, and the ones it
# was hiding are the ones this repo can least afford to leave unrun:
# TestCreateClusterReturnsWithoutDeadlock, TestClusterInit_* (the TOCTOU guards
# that stop two nodes both activating as "first node") and
# TestReconfigureConcurrent_NoBindRace. A deadlock regression test that never
# executes is worse than none, because it reads as coverage.
#
# Not ./tests/... : that would re-run the integration suite, which
# quiet-integration-test already runs with its own 2m budget and its own
# PULSEHA_TEST_LOGLEVEL. ./tests/testutils has no test functions.
test:
	 go test -timeout 300s -v ./internal/...
	 go test -timeout 120s -v ./cmd/...
	 go test -timeout 120s -v ./packages/...
	 go test -timeout 120s -v ./tests/unit/...
testrace:
	 go test -race -timeout 300s -v ./internal/...
	 go test -race -timeout 120s -v ./cmd/...
	 go test -race -timeout 120s -v ./packages/...
	 go test -race -timeout 120s -v ./tests/unit/...
integration-test:
	 @echo "Running integration tests (verbose mode)..."
	 go test -timeout 2m -v ./tests/integration/...
quiet-integration-test:
	 @echo "Running integration tests (quiet mode)..."
	 PULSEHA_TEST_LOGLEVEL=error go test -timeout 2m ./tests/integration/...
test-all: test quiet-integration-test
	 @echo "All tests completed!"
clean:
	go clean -modcache
	rm -f ./rpc/*.pb.go
	rm -f ./rpc/*/*.pb.go
# Install layout (GitHub #92). The defaults are where pulseha.service expects
# things, so a plain `make install` behaves as it always has.
#
#   DESTDIR  stage the whole tree under another root, for packaging:
#            `make install DESTDIR=/tmp/pkgroot`. A staged install is not live,
#            so systemd is not reloaded.
#   PREFIX   move the binaries (SBINDIR defaults to $(PREFIX)/sbin). The
#            installed unit's ExecStart is rewritten to point at them.
#
# The plugin targets and /usr/local/lib/pulseha that used to sit here went
# with the plugin system: ./plugins no longer exists, so every one of them
# failed.
DESTDIR ?=
PREFIX ?= /usr/local
SBINDIR ?= $(PREFIX)/sbin
SYSCONFDIR ?= /etc
SYSTEMDUNITDIR ?= /etc/systemd/system

install:
ifneq ($(shell uname),Linux)
	@echo "Install only available on Linux"
	@exit 1
endif
	install -d -m 0755 $(DESTDIR)$(SBINDIR) $(DESTDIR)$(SYSCONFDIR)/pulseha $(DESTDIR)$(SYSTEMDUNITDIR)
	install -m 0755 ./cmd/pulseha/bin/pulseha $(DESTDIR)$(SBINDIR)/pulseha
	install -m 0755 ./cmd/pulsectl/bin/pulsectl $(DESTDIR)$(SBINDIR)/pulsectl
	sed 's#^ExecStart=/usr/local/sbin/pulseha#ExecStart=$(SBINDIR)/pulseha#' pulseha.service > $(DESTDIR)$(SYSTEMDUNITDIR)/pulseha.service
	chmod 0644 $(DESTDIR)$(SYSTEMDUNITDIR)/pulseha.service
ifeq ($(DESTDIR),)
	systemctl daemon-reload
endif
