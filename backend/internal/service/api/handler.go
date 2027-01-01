// Package api implements the HTTP REST and WebSocket API for gembo.
package api

import (
	"net/http"

	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

// response is the standard JSON envelope for all REST responses.
type response = envelope.Response[openPreflightItem]

// errorPayload is the error of an envelope. Its details list what failed item by
// item, in the shape the preflight uses.
type errorPayload = envelope.Error[openPreflightItem]

// writeJSON encodes v as JSON to w with the given HTTP status code.
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	envelope.JSON(w, status, v)
}

// writeOK writes a successful response envelope.
func writeOK(w http.ResponseWriter, data interface{}) {
	envelope.OK(w, data)
}

// writePage writes a successful response envelope for one page of a read by
// pages. next is the cursor of the page after it, empty on the last.
func writePage(w http.ResponseWriter, data interface{}, next string) {
	envelope.Page(w, data, next)
}

// writeAccepted answers a request that another process will carry out.
func writeAccepted(w http.ResponseWriter, data interface{}) {
	envelope.Data(w, http.StatusAccepted, data)
}

func writeData(w http.ResponseWriter, status int, data interface{}) {
	envelope.Data(w, status, data)
}

// writeErr writes an error response envelope.
func writeErr(w http.ResponseWriter, status int, code, message string) {
	envelope.Fail(w, status, code, message)
}

// writeErrDetails writes an error response envelope that also lists what failed.
func writeErrDetails(w http.ResponseWriter, status int, code, message string, details []openPreflightItem) {
	envelope.FailWith(w, status, code, message, details)
}

// nowTS returns the current time in RFC3339 format for response envelopes.
func nowTS() string {
	return envelope.Now()
}
