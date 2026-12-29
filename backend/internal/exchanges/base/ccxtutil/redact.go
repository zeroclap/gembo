package ccxtutil

import "github.com/zeroclap/gembo/internal/pkg/redact"

// RedactURLs returns text with every URL cut down to its scheme and host, since
// a CCXT error can name a private stream's URL with its listen key in it, or a
// signed request with its signature (redact.URLs).
func RedactURLs(text string) string { return redact.URLs(text) }
