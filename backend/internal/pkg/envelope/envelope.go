// Package envelope writes the JSON envelope of every REST reply, {data, error,
// ts}, and next for a page. The private API and the market handlers it mounts
// (internal/pkg/marketapi, issue #393) both answer in it.
package envelope

import (
	"encoding/json"
	"net/http"
	"time"
)

// Response is the envelope. D is the type of the items of an error's details.
type Response[D any] struct {
	Data  interface{} `json:"data"`
	Error *Error[D]   `json:"error"`
	TS    string      `json:"ts"`
	// Next is where the page after this one starts, for a route that is read by
	// pages; empty (and left out) on the last page and on every other route.
	Next string `json:"next,omitempty"`
}

// Error carries a machine-readable code and human message. Details, when
// present, lists what failed item by item.
type Error[D any] struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details []D    `json:"details,omitempty"`
}

// none is the details of an envelope that never has any.
type none = struct{}

// Now is the current time as an envelope states it.
func Now() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// JSON encodes v as JSON to w with the given HTTP status code.
func JSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// Nothing an API says is kept by a browser, a proxy or a worker to be shown
	// again: what an account holds, or what is served while signed in, must not
	// outlive the session it was for (issue #275).
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Nothing useful we can do at this point.
		return
	}
}

// Data writes a successful envelope with the given status.
func Data(w http.ResponseWriter, status int, data interface{}) {
	JSON(w, status, Response[none]{Data: data, TS: Now()})
}

// OK writes a successful envelope.
func OK(w http.ResponseWriter, data interface{}) {
	Data(w, http.StatusOK, data)
}

// Page writes a successful envelope for one page of a read by pages. next is the
// cursor of the page after it, empty on the last.
func Page(w http.ResponseWriter, data interface{}, next string) {
	JSON(w, http.StatusOK, Response[none]{Data: data, TS: Now(), Next: next})
}

// Fail writes an error envelope.
func Fail(w http.ResponseWriter, status int, code, message string) {
	JSON(w, status, Response[none]{Error: &Error[none]{Code: code, Message: message}, TS: Now()})
}

// FailWith writes an error envelope that also lists what failed.
func FailWith[D any](w http.ResponseWriter, status int, code, message string, details []D) {
	JSON(w, status, Response[D]{Error: &Error[D]{Code: code, Message: message, Details: details}, TS: Now()})
}
