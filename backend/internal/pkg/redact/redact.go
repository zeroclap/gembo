// Package redact takes what may not be kept or passed on out of a text. It
// depends on nothing else of Gembo, so that whatever writes a text down can use
// it.
package redact

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

var urlPattern = regexp.MustCompile(`(?i)\b(?:wss?|https?)://[^\s"'<>]+`)

// URLs returns text with every URL cut down to its scheme and host.
//
// CCXT puts the URL into the errors it returns for a timeout or a lost
// connection. For a private call that URL is not harmless: Binance's user data
// stream is addressed by its listen key (wss://.../ws/<listenKey>), and a signed
// REST request carries its signature in the query. A log line that names the
// venue, and the credential, needs neither.
func URLs(text string) string {
	return urlPattern.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "<url>"
		}
		return u.Scheme + "://" + u.Host + "/<redacted>"
	})
}

// Text is s as it may be stored: its URLs cut down, its NULs dropped, which
// Postgres refuses, and at most n bytes of it, ending on a whole character, with
// "..." where something was left out.
func Text(s string, n int) string {
	const more = "..."
	s = URLs(strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), ""))
	if len(s) <= n {
		return s
	}
	if n <= len(more) {
		return more[:max(n, 0)]
	}
	end := n - len(more)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + more
}
