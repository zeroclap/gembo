#!/bin/sh
# Runs startup.sh's env file and release checks in a Debian 12 container against
# a fake metadata server and Secret Manager (issue #75). Needs Docker and a
# network, for the packages the container installs. Installs and starts no
# Docker itself: that part of the script needs a real VM.
set -eu
dir=$(cd "$(dirname "$0")" && pwd)
exec docker run --rm -v "$dir:/scripts:ro" debian:12 bash /scripts/testdata/startup_test.sh
