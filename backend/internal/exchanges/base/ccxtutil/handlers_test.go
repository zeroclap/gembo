package ccxtutil

import (
	"slices"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// venueHandlers is an instance that handles every kind of frame.
type venueHandlers struct {
	*ccxtpro.Okx
	got []string
}

func (v *venueHandlers) HandleMessage(ccxt.ClientInterface, map[string]any) {
	v.got = append(v.got, "object")
}
func (v *venueHandlers) HandleListMessage(ccxt.ClientInterface, []any) { v.got = append(v.got, "list") }
func (v *venueHandlers) HandleTextMessage(ccxt.ClientInterface, string) {
	v.got = append(v.got, "text")
}
func (v *venueHandlers) HandleBinaryMessage(ccxt.ClientInterface, any) {
	v.got = append(v.got, "binary")
}

// CCXT finds the handlers of a socket's frames by type assertion and drops, with
// no error, what it finds none for. So each kind must come through a wrapper,
// and through one wrapper in another, as wsfeed's is around a venue's guard.
func TestHandlersPassOnEveryKindOfFrame(t *testing.T) {
	api := ccxtpro.NewOkx(nil)
	venue := &venueHandlers{Okx: api}
	api.DerivedExchange = Handlers{Handlers{venue}}
	client := api.Client("wss://example.invalid/ws")

	for _, frame := range []any{map[string]any{"a": 1}, []any{1}, "pong", []byte{1}} {
		api.WsDispatch(client, frame)
	}
	if want := []string{"object", "list", "text", "binary"}; !slices.Equal(venue.got, want) {
		t.Errorf("the venue's handlers got %v, want %v", venue.got, want)
	}
}

// An instance without a handler for a kind of frame ignores it.
func TestHandlersIgnoreAFrameTheVenueDoesNotHandle(t *testing.T) {
	api := ccxtpro.NewBinance(nil)
	api.DerivedExchange = Handlers{api.DerivedExchange}
	api.WsDispatch(api.Client("wss://example.invalid/ws"), []byte{1})
}
