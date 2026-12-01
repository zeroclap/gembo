#!/usr/bin/env bash
# Checks that a log read back from Cloud Logging holds the whole e2e-public
# evidence block, for .github/workflows/e2e-live.yml.
#
# Usage: check-e2e-evidence.sh evidence.txt
#
# Cloud Logging makes a job's lines visible late and not in order, so a read
# that already shows the verdict line can still lack lines before it (issue
# #45). The job's evidence block therefore ends with a line that states how many
# non-blank lines the block holds (internal/e2epublic/report.go,
# EvidenceEndFormat). The block is whole when it has its header, that closing
# line, and exactly that many non-blank lines from the header up to the closing
# line. Blank lines are not counted because Cloud Logging does not keep them.
#
# Exit status: 0 the block is whole, 1 it is not (the reason is on stderr),
# 2 bad usage. A test (internal/e2epublic/evidence_script_test.go) runs this
# script against the real WriteSummary output, so the two cannot drift apart.
set -euo pipefail

if [ "$#" -ne 1 ] || [ ! -r "$1" ]; then
  echo "usage: $0 evidence.txt" >&2
  exit 2
fi

awk '
  BEGIN { header = "=== e2e-public evidence ===" }
  $0 == header { in_block = 1; header_seen = 1; got = 1; next }
  /^=== end of e2e-public evidence: [0-9]+ lines ===$/ {
    trailer_seen = 1; want = $6; in_block = 0; next
  }
  in_block && /[^ \t\r]/ { got++ }
  END {
    if (!header_seen && !trailer_seen) {
      print "no evidence block in the job logs" > "/dev/stderr"; exit 1
    }
    if (!header_seen) {
      print "the evidence header line is missing (closing line says " want " lines)" > "/dev/stderr"; exit 1
    }
    if (!trailer_seen) {
      print "the closing line of the evidence block is missing (" got " lines after the header)" > "/dev/stderr"; exit 1
    }
    if (got != want) {
      print "the evidence block has " got " of " want " lines" > "/dev/stderr"; exit 1
    }
  }
' "$1"
