#!/bin/sh
# Backs up Gembo's database to a Cloud Storage bucket, and restores a backup
# (issue #76). The entrypoint of the backup image.
#
#   once                 one backup; fails unless it is in the bucket
#   daily                one now, then one every 24 hours for as long as it runs
#   restore FILE URL     restores FILE into the empty database at URL
#
# once and daily read DATABASE_URL and BACKUP_BUCKET. The upload is made with
# the token that the VM's metadata server gives for its service account.
# GCE_METADATA_URL and GCS_URL point a test somewhere else.
set -eu

metadata_url=${GCE_METADATA_URL:-http://metadata.google.internal}
storage_url=${GCS_URL:-https://storage.googleapis.com}

fail() {
	echo "backup: $*" >&2
	exit 1
}

once() {
	[ -n "${DATABASE_URL:-}" ] || fail "DATABASE_URL is not set"
	[ -n "${BACKUP_BUCKET:-}" ] || fail "BACKUP_BUCKET is not set"

	dir=$(mktemp -d)
	trap 'rm -rf "$dir"' EXIT
	name="gembo-$(date -u +%Y%m%dT%H%M%SZ).dump"
	file="$dir/$name"

	pg_dump --format=custom --no-owner --no-privileges --file="$file" --dbname="$DATABASE_URL" ||
		fail "pg_dump failed"
	# A dump of the wrong database would upload as happily as one of the right one.
	pg_restore --list "$file" | grep -q 'TABLE DATA public schema_migrations ' ||
		fail "the dump has no schema_migrations table: is DATABASE_URL Gembo's database?"

	token=$(curl -fsS --max-time 20 -H 'Metadata-Flavor: Google' \
		"$metadata_url/computeMetadata/v1/instance/service-accounts/default/token" | jq -er .access_token) ||
		fail "no token from the metadata server"
	# ifGenerationMatch=0: never replace a backup that is there.
	reply=$(curl -sS --fail-with-body --max-time 600 -X POST --upload-file "$file" \
		-H "Authorization: Bearer $token" -H 'Content-Type: application/octet-stream' \
		"$storage_url/upload/storage/v1/b/$BACKUP_BUCKET/o?uploadType=media&ifGenerationMatch=0&name=$name") ||
		fail "upload failed: $reply"

	size=$(wc -c <"$file" | tr -d ' ')
	stored=$(printf '%s' "$reply" | jq -r .size)
	[ "$stored" = "$size" ] || fail "uploaded $size bytes, but the bucket reports $stored"
	echo "backup: uploaded gs://$BACKUP_BUCKET/$name ($size bytes)"
}

daily() {
	trap 'exit 0' TERM INT
	while :; do
		# A process of its own, so that set -e holds inside it.
		if "$0" once; then
			pause=86400
		else
			pause=600
			echo "backup: trying again in 10 minutes" >&2
		fi
		sleep "$pause" &
		wait $!
	done
}

restore() {
	[ $# -eq 2 ] || fail "usage: restore FILE DATABASE_URL"
	file=$1
	target=$2
	[ -r "$file" ] || fail "cannot read $file"

	tables=$(psql --no-psqlrc -At -v ON_ERROR_STOP=1 --dbname="$target" -c \
		"SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog', 'information_schema')") ||
		fail "cannot read the target database"
	[ "$tables" = 0 ] || fail "the target database is not empty ($tables tables): restore only into a new one"

	pg_restore --no-owner --no-privileges --exit-on-error --single-transaction --dbname="$target" "$file" ||
		fail "pg_restore failed, and restored nothing"

	# What came back, to compare with what was expected.
	psql --no-psqlrc -At -v ON_ERROR_STOP=1 --dbname="$target" <<'SQL'
SELECT 'schema version ' || version || CASE WHEN dirty THEN ' (dirty)' ELSE '' END FROM schema_migrations;
SELECT format('SELECT %L || count(*) FROM public.%I', table_name || ' rows: ', table_name)
  FROM information_schema.tables
 WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
 ORDER BY table_name \gexec
SQL
	echo "backup: restored $file"
}

case "${1:-}" in
once) once ;;
daily) daily ;;
restore)
	shift
	restore "$@"
	;;
*) fail "usage: once | daily | restore FILE DATABASE_URL" ;;
esac
