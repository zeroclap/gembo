#!/bin/sh
# The entrypoint of a release image: unpacks the release onto the VM.
#   docker run --rm -v /opt/gembo:/opt/gembo ghcr.io/zeroclap/gembo-release:VERSION
set -eu
version=$(cat /release/VERSION)
dest=/opt/gembo/releases/$version
mkdir -p "$dest"
# Everything the release holds: the public one has a Caddyfile beside the rest.
for file in /release/*; do
	[ "$file" = /release/install.sh ] || cp "$file" "$dest/"
done
echo "unpacked $version. To run it: /opt/gembo/releases/$version/deploy.sh"
