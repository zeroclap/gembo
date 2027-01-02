#!/bin/sh
# Builds a release and pushes it to a registry: the image of every service and
# of the web app, then the two release images, each holding a compose file and the digest of every
# image it names. One is the trading stack's, one the public stack's (issue
# #393, public/).
#
#   build.sh VERSION PREFIX      e.g. build.sh v0.1.0 ghcr.io/zeroclap/gembo
#
# The images are PREFIX-<service>:VERSION, PREFIX-public-release:VERSION and
# PREFIX-release:VERSION. PLATFORM (default linux/amd64, the VM's), BACKEND and
# FRONTEND (the sources to build) can be set.
#
# GEMBO_REGISTRY_LOGIN, when set, is a shell command that signs in to the
# registry. It runs before every push, and before each new attempt of one. CI
# sets it (.github/workflows/release.yml); a local registry needs none.
set -eu
[ $# -eq 2 ] || {
	echo "usage: build.sh VERSION PREFIX" >&2
	exit 2
}
version=$1
prefix=$2
platform=${PLATFORM:-linux/amd64}
release=$(cd "$(dirname "$0")" && pwd)
backend=${BACKEND:-$(cd "$release/../.." && pwd)}
frontend=${FRONTEND:-$(cd "$release/../../../frontend" && pwd)}
revision=$(git -C "$backend" rev-parse HEAD 2>/dev/null || echo unknown)

echo "$version" | grep -Eqx '[A-Za-z0-9][A-Za-z0-9._-]{0,127}' || {
	echo "build.sh: $version cannot be an image tag" >&2
	exit 2
}
# A version is released once: a VM that names it must always get the same one.
if docker pull --quiet --platform "$platform" "$prefix-release:$version" >/dev/null 2>&1; then
	echo "build.sh: $version is already released" >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# What goes into each release image.
private=$work/private
public=$work/public
mkdir "$private" "$public"
cp "$release/compose.yml" "$release/Caddyfile" "$private/"
cp "$release/public/compose.yml" "$release/public/Caddyfile" "$public/"
for dir in "$private" "$public"; do
	cp "$release/compose.sh" "$release/deploy.sh" "$release/install.sh" "$dir/"
	echo "$version" >"$dir/VERSION"
done
: >"$work/all.env"

# Pushes an image. A sign-in made once, before the build, was not enough on CI:
# a build takes about 35 s an image, and ghcr denied ("error from registry:
# denied") the pushes made some four minutes after the sign-in, the third and the
# fourth new package of two releases in a row, while the earlier ones had worked.
# So every push signs in again, and one that still fails is tried twice more
# after a pause (GEMBO_PUSH_PAUSE seconds, 15 by default).
push() {
	attempt=1
	while :; do
		if [ -n "${GEMBO_REGISTRY_LOGIN:-}" ]; then
			sh -c "$GEMBO_REGISTRY_LOGIN" >/dev/null || echo "build.sh: the registry sign-in failed" >&2
		fi
		docker push --quiet "$1" && return 0
		if [ "$attempt" -ge 3 ]; then
			echo "build.sh: cannot push $1" >&2
			return 1
		fi
		echo "build.sh: push of $1 failed (attempt $attempt of 3), trying again" >&2
		sleep "${GEMBO_PUSH_PAUSE:-15}"
		attempt=$((attempt + 1))
	done
}

label() {
	printf '%s' "--label org.opencontainers.image.source=https://github.com/zeroclap/gembo --label org.opencontainers.image.revision=$revision --label org.opencontainers.image.version=$version"
}

# publish SERVICE: pushes the image built for it and records its digest.
publish() {
	image=$prefix-$1:$version
	push "$image"
	digest=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image" | grep -m1 "^$prefix-$1@sha256:")
	echo "GEMBO_IMAGE_$(echo "$1" | tr 'a-z-' 'A-Z_')=$digest" >>"$work/all.env"
}

for service in migrate market-data-collector account-data-collector api public-api admin-api arbitrage-worker position-manager notifier wallet-manager backup; do
	# shellcheck disable=SC2046 # the labels are separate words
	docker build --platform "$platform" -f "$backend/deployments/Dockerfile" --target "$service" $(label) --tag "$prefix-$service:$version" "$backend"
	publish "$service"
done
# The web app (issue #396, part 4), which is the trading stack's alone.
# shellcheck disable=SC2046
docker build --platform "$platform" -f "$frontend/Dockerfile" $(label) --tag "$prefix-web:$version" "$frontend"
publish web

# Each release names the images of its own stack.
grep -v '^GEMBO_IMAGE_PUBLIC_API=' "$work/all.env" >"$private/images.env"
grep -E '^GEMBO_IMAGE_(MARKET_DATA_COLLECTOR|ARBITRAGE_WORKER|PUBLIC_API)=' "$work/all.env" >"$public/images.env"

# The trading stack's release goes last: its presence is what says the version is
# released.
for name in public-release release; do
	dir=$private
	[ "$name" = release ] || dir=$public
	# shellcheck disable=SC2046
	docker build --platform "$platform" -f "$release/Dockerfile" $(label) --tag "$prefix-$name:$version" "$dir"
	push "$prefix-$name:$version"
done
echo "released $version:"
cat "$work/all.env"
