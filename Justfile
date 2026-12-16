# Justfile for invoke.
#
# CI runs these same commands directly (see .github/workflows/ci.yml) to
# avoid a third-party setup action; keep the two in sync.

set shell := ["bash", "-euo", "pipefail", "-c"]

# Full local verification: the checks CI runs that need no container
# runtime.
default: check

# Format-check, lint, tidy-check, cross-build, race tests.
check: workspace-check fmt-check lint tidy-check build-windows test-race

# Install the pinned development tools that `check` needs.
#
# The version lives in .golangci-version rather than here, because CI
# runs these commands directly rather than installing just, and so cannot
# call this recipe. A file both sides read is what keeps the binary they
# install the same one.
#
# just itself is not installable this way; see CONTRIBUTING.md.
tools:
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(cat .golangci-version)

# Fail if the workspace demands a newer toolchain than the modules do.
#
# `go work init` and `go work sync` stamp the running toolchain's exact
# patch version into go.work. Whoever runs them on a newer Go than the
# modules declare makes the tree unbuildable for everyone else — including
# CI, which installs the version go.mod names.
workspace-check:
    #!/usr/bin/env bash
    set -euo pipefail

    workspace=$(awk '/^go /{print $2; exit}' go.work)
    module=$(awk '/^go /{print $2; exit}' go.mod)

    if [[ "$workspace" != "$module" ]]; then
        echo "go.work declares go $workspace but go.mod declares go $module" >&2
        echo "run: go work edit -go=$module" >&2
        exit 1
    fi

# Build all packages, in every module.
build:
    go build ./...
    cd docker && go build ./...

# Cross-build for Windows: everything must compile there, even though
# execution semantics are POSIX-only.
#
# vet as well as build, because `go build` does not compile _test.go
# files: a test using a POSIX-only symbol left the claim false in the one
# place neither this recipe nor CI could see it.
build-windows:
    GOOS=windows go build ./...
    GOOS=windows go vet ./...
    cd docker && GOOS=windows go build ./...
    cd docker && GOOS=windows go vet ./...

# Run tests. The docker provider's contracts need a daemon and are behind
# a build tag; see test-docker.
test:
    go test ./...
    cd docker && go test ./...

# Run tests with the race detector.
#
# The timeout is below CI's job bound, so a hung test is ended by Go —
# which prints every goroutine's stack — rather than by the runner, which
# prints nothing.
test-race:
    go test -race -timeout 5m ./...
    cd docker && go test -race -timeout 5m ./...

# Run the docker provider's contract suite against a real container.
# Requires a reachable daemon, so it is not part of `check`.
test-docker:
    cd docker && go test -tags docker -race -timeout 15m ./...

# Run the SSH provider's contract suite against a real OpenSSH server in a
# container. The in-process server used by the unit lane implements what
# this repository believes the protocol does; only a real one can show
# where that belief is wrong. Requires a container runtime.
test-openssh:
    go test -tags openssh -race -timeout 15m ./ssh/

# Compare the providers against each other. The contract suite asks
# whether each obeys a stated rule; this asks whether they agree on
# everything else. Needs a container runtime for the ssh and docker
# targets, so it is part of the integration lanes rather than `check`.
test-parity:
    cd docker && go test -tags docker -race -timeout 15m -run TestProviderParity ./...

# Every integration lane: all need a container runtime, so none is part
# of `check`.
test-integration: test-docker test-openssh

# Run linters across every module, including the tests behind build tags.
#
# The integration tests compile only under their tags, so a run without
# them lints neither the openssh lane nor the docker one — a thousand
# lines that CI checks and `check` could not fail on. The docker module's
# tagged run is a superset of its untagged one, so it replaces it.
lint:
    golangci-lint config verify
    golangci-lint run ./...
    golangci-lint run --build-tags openssh ./ssh/
    cd docker && golangci-lint run --build-tags docker ./...

# Apply the configured formatters (gofumpt, gci).
fmt:
    golangci-lint fmt ./...
    cd docker && golangci-lint fmt ./...

# Fail if any file needs formatting.
fmt-check:
    golangci-lint fmt --diff ./...
    cd docker && golangci-lint fmt --diff ./...

# Tidy go.mod/go.sum in both modules.
#
# The submodule is tidied with the workspace off, the way a consumer
# resolves it: against the published core module its go.mod names, not the
# local checkout the workspace would substitute.
tidy:
    go mod tidy
    cd docker && GOWORK=off go mod tidy

# Scan both modules for known vulnerabilities in code they reach. Needs
# the network, to read the vulnerability database, so it is not part of
# `check`; CI runs it on every change and nightly. The pinned version
# lives in .govulncheck-version, which CI reads too.
vulncheck:
    go run "golang.org/x/vuln/cmd/govulncheck@$(cat .govulncheck-version)" ./...
    cd docker && go run "golang.org/x/vuln/cmd/govulncheck@$(cat ../.govulncheck-version)" ./...

# Fuzz a download's archive handling for TIME (e.g. 2m). The seed inputs
# run with every `test`; this explores beyond them, as CI does nightly.
fuzz TIME="1m":
    cd docker && go test -run='^$' -fuzz='^FuzzDownloadStaysInside$' -fuzztime={{TIME}} .

# Fail if either module's go.mod/go.sum needs tidying.
tidy-check:
    go mod tidy -diff
    cd docker && GOWORK=off go mod tidy -diff

# Prove a release of both modules without publishing it (e.g. v1.4.0).
#
# Tags the commit checked out, builds both modules from those tags the way
# a consumer would, and removes the tags again. Uncommitted changes are not
# part of it. The release itself is cut by the Release workflow, which runs
# the same script; see RELEASING.md.
release-prove VERSION:
    .github/release.sh "{{VERSION}}"

# Point main's copy of the submodule at a released core VERSION.
#
# Not part of releasing: the submodule's tag already requires the core it
# was released with. Main needs this only before the submodule can use
# what that core release added. Commit the result on a branch, as any
# other change.
docker-require VERSION:
    cd docker && go mod edit -require="github.com/ruffel/invoke@{{VERSION}}" && GOWORK=off go mod tidy
