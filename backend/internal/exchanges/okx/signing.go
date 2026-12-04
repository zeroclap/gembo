package okx

import ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

// textHeaders makes a CCXT OKX instance send its signed headers as text.
//
// CCXT Go (4.5.92, and still 4.5.96) builds OK-ACCESS-TIMESTAMP as a *string and
// formats every header with %v, so OKX gets a memory address and refuses every
// private REST request (code 50112). Public requests carry no headers.
//
// CCXT signs through the instance's DerivedExchange field, which holds the
// instance itself. Embedding it there keeps every other method, including the
// ones CCXT reaches by type assertion, and replaces Sign alone.
//
// Once CCXT sends the header as text this changes nothing and can go;
// TestSignedRequestHeaders tells whether it still can.
type textHeaders struct{ *ccxtpro.Okx }

// Sign signs as CCXT does, then replaces each string pointer among the headers
// with the string it points to.
func (t textHeaders) Sign(path string, optionalArgs ...any) any {
	signed := t.Okx.Sign(path, optionalArgs...)
	request, _ := signed.(map[string]any)
	headers, _ := request["headers"].(map[string]any)
	for name, value := range headers {
		if text, ok := value.(*string); ok && text != nil {
			headers[name] = *text
		}
	}
	return signed
}
