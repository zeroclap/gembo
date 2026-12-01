# Frozen recording

A copy of the first Bybit recording (issue #5): raw CCXT responses for BTC and
ETH.

Tests that pin exact prices or timings read this copy, here and in
`internal/e2epublic`, because the venues' own recordings under
`internal/exchanges/<venue>/testdata/fixtures/` are rewritten by
`make test-integration`. Do not re-record or edit these files.

The directory is deliberately not named `fixtures`, so the replay gate does not
take it for a venue's recording.
