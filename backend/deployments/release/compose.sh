#!/bin/sh
# docker compose for the release this file is in, with its images and the VM's
# settings and secrets. For example: compose.sh ps, compose.sh logs edge.
set -eu
dir=$(cd -P "$(dirname "$0")" && pwd)
env_file=${GEMBO_ENV_FILE:-/etc/gembo/gembo.env}
[ -r "$env_file" ] || {
	echo "compose.sh: cannot read $env_file" >&2
	exit 1
}
cd "$dir"
# images.env comes last, so that nothing in the VM's file replaces an image.
exec docker compose --env-file "$env_file" --env-file "$dir/images.env" "$@"
