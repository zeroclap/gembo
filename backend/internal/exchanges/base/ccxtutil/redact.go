package ccxtutil

import (
	"net/url"
	"regexp"
)

var urlPattern = regexp.MustCompile(`(?i)\b(?:wss?|https?)://[^\s"'<>]+`)

// RedactURLs returns text with every URL cut down to its scheme and host.
//
// CCXT puts the URL into the errors it returns for a timeout or a lost
// connection. For a private call that URL is not harmless: Binance's user data
// stream is addressed by its listen key (wss://.../ws/<listenKey>), and a signed
// REST request carries its signature in the query. A log line that names the
// venue, and the credential, needs neither.
func RedactURLs(text string) string {
	return urlPattern.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "<url>"
		}
		return u.Scheme + "://" + u.Host + "/<redacted>"
	})
}
