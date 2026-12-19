// Package api implements the HTTP REST and WebSocket API for gembo.
package api

import (
	"encoding/json"
	"net/http"
	"time"
)

// response is the standard JSON envelope for all REST responses.
type response struct {
	Data  interface{}   `json:"data"`
	Error *errorPayload `json:"error"`
	TS    string        `json:"ts"`
	// Next is where the page after this one starts, for a route that is read by
	// pages; empty (and left out) on the last page and on every other route.
	Next string `json:"next,omitempty"`
}

// errorPayload carries a machine-readable code and human message. Details, when
// present, lists what failed item by item, in the shape the preflight uses.
type errorPayload struct {
	Code    string              `json:"code"`
	Message string              `json:"message"`
	Details []openPreflightItem `json:"details,omitempty"`
}

// writeJSON encodes v as JSON to w with the given HTTP status code.
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// Nothing the API says is kept by a browser, a proxy or a worker to be shown
	// again: what an account holds, or what is served while signed in, must not
	// outlive the session it was for (issue #275).
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Nothing useful we can do at this point.
		return
	}
}

// writeOK writes a successful response envelope.
func writeOK(w http.ResponseWriter, data interface{}) {
	writeData(w, http.StatusOK, data)
}

// writePage writes a successful response envelope for one page of a read by
// pages. next is the cursor of the page after it, empty on the last.
func writePage(w http.ResponseWriter, data interface{}, next string) {
	writeJSON(w, http.StatusOK, response{
		Data: data,
		TS:   time.Now().UTC().Format(time.RFC3339),
		Next: next,
	})
}

// writeAccepted answers a request that another process will carry out.
func writeAccepted(w http.ResponseWriter, data interface{}) {
	writeData(w, http.StatusAccepted, data)
}

func writeData(w http.ResponseWriter, status int, data interface{}) {
	writeJSON(w, status, response{
		Data:  data,
		Error: nil,
		TS:    time.Now().UTC().Format(time.RFC3339),
	})
}

// writeErr writes an error response envelope.
func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, response{
		Data:  nil,
		Error: &errorPayload{Code: code, Message: message},
		TS:    time.Now().UTC().Format(time.RFC3339),
	})
}

// writeErrDetails writes an error response envelope that also lists what failed.
func writeErrDetails(w http.ResponseWriter, status int, code, message string, details []openPreflightItem) {
	writeJSON(w, status, response{
		Data:  nil,
		Error: &errorPayload{Code: code, Message: message, Details: details},
		TS:    time.Now().UTC().Format(time.RFC3339),
	})
}

// nowTS returns the current time in RFC3339 format for response envelopes.
func nowTS() string {
	return time.Now().UTC().Format(time.RFC3339)
}
