#!/usr/bin/env bash
#
# Builds a release of both modules from the commit checked out here, and
# proves a consumer could use it, before anything is public:
#
#     .github/release.sh v1.4.0          # prove it, then remove the tags
#     .github/release.sh --keep v1.4.0   # leave the tags for pushing
#     .github/release.sh --check v1.4.0  # only ask whether the version is usable
#
# The core tag, vX.Y.Z, names the checked-out commit. The submodule's tag,
# docker/vX.Y.Z, names a commit made here that requires that core version.
# It is a child of the first and is never on main. The core's tag has to be
# on main: the go command derives the version of an untagged commit from
# the tags behind it, so with the core's tag elsewhere main would look
# older than the release cut from it.
#
# Both tags are resolved from this repository rather than from GitHub, so
# the checksums the submodule records are those of the code being released
# and nothing has to be pushed to learn them. The work happens in a
# temporary worktree and module cache; the checkout is left as it was.
# Nothing is pushed: the release workflow does that.
set -euo pipefail

module=github.com/ruffel/invoke

fail() {
	echo "release: $*" >&2
	exit 1
}

mode=prove
case "${1:-}" in
--keep | --check)
	mode=${1#--}
	shift
	;;
esac

version=${1-}

# Only v1: a later major needs a new module path, which no tag can give it.
if [[ $# -ne 1 || ! $version =~ ^v1\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
	echo "usage: .github/release.sh [--check|--keep] <version>, like v1.4.0" >&2
	exit 2
fi

root=$(git rev-parse --show-toplevel)
cd "$root"

# A shallow clone can be missing the tags and history the checks below and
# the go command read.
if [[ $(git rev-parse --is-shallow-repository) == true ]]; then
	fail "this clone is shallow; fetch its full history first"
fi

for tag in "$version" "docker/$version"; do
	if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
		fail "$tag already exists"
	fi
done

# Compared across both modules, so a version only one of them reached is
# still passed.
latest=$(git tag --list 'v*' 'docker/v*' | sed 's|^docker/||' | sort -V | tail -n 1)
if [[ -n $latest && $(printf '%s\n' "$latest" "$version" | sort -V | tail -n 1) != "$version" ]]; then
	fail "$version is not newer than $latest"
fi

for file in go.mod docker/go.mod; do
	if [[ $(git show "HEAD:$file" | grep -cE '^[[:space:]]*replace[[:space:](]') -ne 0 ]]; then
		fail "$file contains a replace directive, which a released module must not"
	fi
done

if [[ $mode == check ]]; then
	echo "release: $version can be released"
	exit 0
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/invoke-release.XXXXXX")
finished=false

cleanup() {
	# A failure can leave the shell inside the directory removed below, and
	# git runs nowhere that no longer exists.
	cd "$root"
	git worktree remove --force "$work/tree" 2>/dev/null || true
	rm -rf "$work"

	if [[ $mode != keep || $finished != true ]]; then
		git tag -d "$version" "docker/$version" >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT

# Read both modules from this repository. GOPRIVATE keeps them away from the
# proxy and the checksum database, neither of which may hear of a version
# that might not be released; everything else resolves as usual. The module
# cache is a temporary one, so an unreleased version never enters the real
# one.
export GOPRIVATE=$module
export GOWORK=off
export GOMODCACHE=$work/modcache
export GOFLAGS=-modcacherw
export GIT_CONFIG_COUNT=2
export GIT_CONFIG_KEY_0=url.file://$root.insteadOf
export GIT_CONFIG_VALUE_0=https://$module
export GIT_CONFIG_KEY_1=protocol.file.allow
export GIT_CONFIG_VALUE_1=always

git tag --no-sign "$version" HEAD
git worktree add --quiet --detach "$work/tree" HEAD

(
	cd "$work/tree/docker"
	go mod edit -require="$module@$version"
	go mod tidy
)

cd "$work/tree"

changed=$(git status --porcelain | sed 's/^...//' | grep -vxE 'docker/go\.(mod|sum)' || true)
if [[ -n $changed ]]; then
	fail "requiring $version changed more than docker/go.mod and docker/go.sum: $changed"
fi

# There is always something to commit: the version is a new one, so
# nothing can require it yet.
git commit --quiet \
	--message "release: docker/$version" \
	--message "Requires the core module at $version, $(git rev-parse --short HEAD)." \
	-- docker/go.mod docker/go.sum
git tag --no-sign "docker/$version" HEAD

# What a consumer does. The program comes first: go get records checksums
# only for packages something already imports.
mkdir "$work/consumer"
cd "$work/consumer"
go mod init example.com/consumer 2>/dev/null
cat >main.go <<'GO'
package main

import (
	_ "github.com/ruffel/invoke"
	_ "github.com/ruffel/invoke/docker"
	_ "github.com/ruffel/invoke/fake"
	_ "github.com/ruffel/invoke/invoketest"
	_ "github.com/ruffel/invoke/local"
	_ "github.com/ruffel/invoke/ssh"
)

func main() {}
GO
go get "$module/docker@$version"
go mod tidy
go build ./...

# The submodule alone was asked for, so the core version here is the one it
# requires.
resolved=$(go list -m -f '{{.Version}}' "$module")
if [[ $resolved != "$version" ]]; then
	fail "docker/$version requires the core module at $resolved, not $version"
fi

cd "$root"
finished=true

echo "release: $version is $(git rev-parse --short "$version^{commit}")"
echo "release: docker/$version is $(git rev-parse --short "docker/$version^{commit}")"
if [[ $mode == prove ]]; then
	echo "release: both modules build for a consumer; the tags were not kept"
fi
