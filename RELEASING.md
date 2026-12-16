# Releasing

This repository holds two modules:

- `github.com/ruffel/invoke` — the core module, tagged `vX.Y.Z`
- `github.com/ruffel/invoke/docker` — the Docker provider, tagged
  `docker/vX.Y.Z`

They are released together and share a version number. The versioning
policy itself is in the README, under Stability.

## Cutting a release

Run the **Release** workflow from `main`, from the repository's Actions
tab or with `gh`. It publishes nothing unless told to, so start with a dry
run:

```sh
gh workflow run release.yml --ref main -f version=v1.4.0
```

The draft release, which release-drafter keeps current as pull requests
merge, names the version to use: `gh release list` shows it. When the dry
run passes, cut the release:

```sh
gh workflow run release.yml --ref main -f version=v1.4.0 -f dry-run=false
```

The run:

1. checks the version is well formed, unused, and newer than the last;
2. runs everything CI runs, the integration lanes included;
3. tags both modules locally and builds a consumer of them;
4. waits for approval, then pushes both tags together or neither;
5. builds a consumer again, this time from the public module proxy.

Then publish the draft release, attached to the `v1.4.0` tag.
Release-drafter rewrites the draft on every push to main, so apply any
edited notes just before publishing rather than earlier.

`just release-prove v1.4.0` runs step 3 alone on your own machine, against
the commit checked out, and leaves no tags behind.

## Where the tags point

The submodule depends on the core module, and Go resolves that dependency
by version rather than by directory. During development the two find each
other through `go.work`, which a consumer does not have; what a consumer
gets is whatever `docker/go.mod` names. A submodule tagged without
changing that compiles in this repository and nowhere else, because it
still names the previous core release.

So `vX.Y.Z` is the commit on main the workflow ran from, and
`docker/vX.Y.Z` is a child of it that changes only `docker/go.mod` and
`docker/go.sum`, to require that core version. The child is never merged:
nothing on main has to change for a release, and there is no moment when
one module is published and the other is not. `.github/release.sh` makes
both, and says how it learns the core's checksum before the core is
public.

Main's own `docker/go.mod` therefore goes on naming an older core release.
Raise it with `just docker-require v1.4.0`, in an ordinary pull request,
when the submodule needs something that release added.

## Repository settings it relies on

- An environment named `release`, with a required reviewer and limited to
  the `main` branch. Without one GitHub creates it unprotected, and step 4
  does not wait.
- A tag ruleset that blocks updating and deleting `v*` and `docker/v*`.

## If something goes wrong

Nothing is public until step 4, so a failure before it needs only a fix
and another run.

After it, a version is permanent: the proxy keeps serving it whatever
becomes of the tag. Publish a corrected patch version instead, and add the
bad version to the `retract` block in go.mod, and in `docker/go.mod`, so
the go command steers consumers off it. If only the last step failed, the
proxy may have been slow; check again without a new tag:

```sh
gh workflow run release-verify.yml -f version=v1.4.0
```

## History on the proxy

Versions up to `v0.1.0` were published under an older layout, with
providers in `providers/*` submodules. Those submodule tags were later
deleted and the proxy never cached them, so the old versions resolve but
do not build: `go get github.com/ruffel/invoke@v0.1.0` succeeds, and the
consumer's next `go mod tidy` fails asking for `providers/*` revisions
that no longer exist anywhere.

`go.mod` therefore retracts `[v0.0.1, v0.1.0]`. The go command reads
retractions from the latest release, then hides those versions from
version lists and warns anyone already on them — so the directive takes
effect with the first release that carries it. The `providers/*` paths
themselves cannot be retracted: retraction is a statement a module makes
about its own versions, and no new version of those paths will ever
exist to make it.
