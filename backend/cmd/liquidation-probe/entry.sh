#!/bin/sh
# The image's entry point: builds what the command needs from the mounted
# checkout and becomes the probe, so that Ctrl-C reaches it.
set -eu
cd /src/backend
bin=/tmp/bin
go build -buildvcs=false -o "$bin/liquidation-probe" ./cmd/liquidation-probe
if [ "$1" = gembo ]; then
	for s in api market-data-collector account-data-collector arbitrage-worker position-manager; do
		go build -buildvcs=false -o "$bin/$s" "./cmd/$s"
	done
	(cd /src/cli && go build -buildvcs=false -o "$bin/gembo" ./cmd/gembo)
	set -- "$@" -bin-dir "$bin" -postgres-bin "$(dirname "$(ls /usr/lib/postgresql/*/bin/initdb)")"
fi
exec "$bin/liquidation-probe" "$@"
