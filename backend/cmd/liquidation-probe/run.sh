#!/usr/bin/env bash
# Runs liquidation-probe in Docker, so that nothing but Docker is needed. See
# README.md. SENDS REAL ORDERS in every command but plan and collect.
#
# Keys are read from the .env file next to this script, which git ignores. They
# are on no command line.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"

if [ $# -eq 0 ]; then
	echo "usage: $0 plan|run|gembo|collect|close -legs bybit:long,okx:short [flags]" >&2
	exit 2
fi
command=$1

# Docker takes each value as written: nothing in the file is run or expanded.
env_flags=()
if [ "$command" != plan ]; then
	if [ ! -f "$here/.env" ]; then
		echo "no $here/.env: put the LIQ_<VENUE>_ keys in it (see README.md)" >&2
		exit 1
	fi
	env_flags=(--env-file "$here/.env")
fi

# Binance's sub-accounts, which the CI account is, cannot use more than 5x, so
# its keys can come from a main account instead: BINANCE_API_KEY and
# BINANCE_API_SECRET in backend/.env.production, when that file exists. They go
# to the container by name, after the .env file, and so replace its LIQ_BINANCE_*.
binance_file=${LIQ_BINANCE_ENV_FILE:-$repo/backend/.env.production}
unquote() {
	local v=$1
	case "$v" in
	\"*\") v=${v#\"}; v=${v%\"} ;;
	\'*\') v=${v#\'}; v=${v%\'} ;;
	esac
	printf '%s' "$v"
}
if [ "$command" != plan ] && [ -f "$binance_file" ]; then
	case "$*" in
	*binance:*)
		key="" secret=""
		while IFS= read -r line || [ -n "$line" ]; do
			line=${line%$'\r'}
			case "$line" in
			BINANCE_API_KEY=*) key=$(unquote "${line#*=}") ;;
			BINANCE_API_SECRET=*) secret=$(unquote "${line#*=}") ;;
			esac
		done < "$binance_file"
		if [ -z "$key" ] || [ -z "$secret" ]; then
			echo "$binance_file has no BINANCE_API_KEY and BINANCE_API_SECRET" >&2
			exit 1
		fi
		export LIQ_BINANCE_API_KEY=$key LIQ_BINANCE_API_SECRET=$secret
		env_flags+=(-e LIQ_BINANCE_API_KEY -e LIQ_BINANCE_API_SECRET)
		echo "binance: using the keys in $binance_file" >&2
		;;
	esac
fi

echo "preparing the image and building (the first time takes a few minutes)" >&2
docker build -q -t gembo-liquidation-probe "$here" >/dev/null

tty=-i
if [ -t 0 ] && [ -t 1 ]; then tty=-it; fi
exec docker run --rm --init "$tty" \
	-v "$repo":/src \
	-v gembo_liq_mod:/home/probe/mod -v gembo_liq_cache:/home/probe/cache \
	${env_flags[@]+"${env_flags[@]}"} \
	gembo-liquidation-probe "$@"
