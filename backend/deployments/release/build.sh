#!/bin/sh
# Builds a release and pushes it to a registry: the image of every service, then
# the release image, which holds the compose file and the digest of each.
#
#   build.sh VERSION PREFIX      e.g. build.sh v0.1.0 ghcr.io/zeroclap/gembo
#
# The images are PREFIX-<service>:VERSION and PREFIX-release:VERSION. PLATFORM
# (default linux/amd64, the VM's) and BACKEND (the source to build) can be set.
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
cp "$release/compose.yml" "$release/compose.sh" "$release/deploy.sh" "$release/install.sh" "$work/"
echo "$version" >"$work/VERSION"
: >"$work/images.env"

label() {
	printf '%s' "--label org.opencontainers.image.source=https://github.com/zeroclap/gembo --label org.opencontainers.image.revision=$revision --label org.opencontainers.image.version=$version"
}

for service in migrate market-data-collector account-data-collector api arbitrage-worker position-manager backup; do
	image=$prefix-$service:$version
	# shellcheck disable=SC2046 # the labels are separate words
	docker build --platform "$platform" -f "$backend/deployments/Dockerfile" --target "$service" $(label) --tag "$image" "$backend"
	docker push --quiet "$image"
	digest=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image" | grep -m1 "^$prefix-$service@sha256:")
	echo "GEMBO_IMAGE_$(echo "$service" | tr 'a-z-' 'A-Z_')=$digest" >>"$work/images.env"
done

# shellcheck disable=SC2046
docker build --platform "$platform" -f "$release/Dockerfile" $(label) --tag "$prefix-release:$version" "$work"
docker push --quiet "$prefix-release:$version"
echo "released $version:"
cat "$work/images.env"
