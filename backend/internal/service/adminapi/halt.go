package adminapi

// The platform halt (issue #398). Halting stops, for every user, whatever opens
// or adds to a position: the order guard's kill switch, which position-manager
// obeys. Closing, reducing, stop-losses, exit rules and added margin go on.
// Every halt is kept, with who started, changed and ended it.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/store"
)

// maxBody bounds what one request may send.
const maxBody = 16 << 10

// How many halts a list holds when not said, and at most.
const (
	defaultHalts = 50
	maxHalts     = 500
)

// WaitingView is what of all users can open once trading resumes.
type WaitingView struct {
	Trades  int `json:"trades"`
	Entries int `json:"entries"`
}

// HaltStatus is the halt as staff see it, and what hangs on it.
type HaltStatus struct {
	Halted bool `json:"halted"`
	// Halt is the halt that holds, null while trading is on.
	Halt *domain.PlatformHalt `json:"halt"`
	// Waiting is what of all users can open once trading resumes.
	Waiting WaitingView `json:"waiting"`
	// SuggestedMessages are what users are told by a halt of each kind whose
	// writer gives no message.
	SuggestedMessages map[domain.HaltKind]string `json:"suggested_messages"`
}

// HaltReply is the answer of a halt.
type HaltReply struct {
	HaltStatus
	// Started is false when trading was halted already, and nothing changed.
	Started bool `json:"started"`
}

// ResumeReply is the answer of a resume.
type ResumeReply struct {
	HaltStatus
	// Resumed is false when trading was not halted.
	Resumed bool `json:"resumed"`
	// Ended is the halt that ended, null when none did.
	Ended *domain.PlatformHalt `json:"ended"`
}

func (h *Handler) status(ctx context.Context, current *domain.PlatformHalt) (HaltStatus, error) {
	waiting, err := h.halts.AllWaitingOpens(ctx)
	if err != nil {
		return HaltStatus{}, err
	}
	return HaltStatus{
		Halted: current != nil, Halt: current,
		Waiting: WaitingView{Trades: waiting.Trades, Entries: waiting.Entries},
		SuggestedMessages: map[domain.HaltKind]string{
			domain.HaltIncident:    domain.HaltIncident.SuggestedMessage(),
			domain.HaltMaintenance: domain.HaltMaintenance.SuggestedMessage(),
		},
	}, nil
}

// failed answers a request the server could not carry out. The error is logged
// and not served.
func failed(w http.ResponseWriter, what string, err error) {
	slog.Error("admin api: "+what, "error", err)
	envelope.Fail(w, http.StatusInternalServerError, "internal", what+" failed: see the admin API's log")
}

func (h *Handler) handleGetHalt(w http.ResponseWriter, r *http.Request) {
	current, err := h.halts.CurrentHalt(r.Context())
	if err != nil {
		failed(w, "reading the halt", err)
		return
	}
	status, err := h.status(r.Context(), current)
	if err != nil {
		failed(w, "counting what waits", err)
		return
	}
	envelope.OK(w, status)
}

type haltRequest struct {
	Kind         domain.HaltKind `json:"kind"`
	Message      string          `json:"message"`
	Note         string          `json:"note"`
	ExpectedBack *time.Time      `json:"expected_back"`
}

// readBody reads a JSON body into out. An empty one is accepted when optional.
func readBody(w http.ResponseWriter, r *http.Request, out any, optional bool) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(out)
	if err == nil || (optional && errors.Is(err, io.EOF)) {
		return true
	}
	envelope.Fail(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
	return false
}

// checkTexts refuses a message or a note that is too long, and a time that has
// passed. An empty code is that they are fine.
func (h *Handler) checkTexts(message, note string, back *time.Time) (code, text string) {
	switch {
	case len(message) > domain.MaxHaltMessage:
		return "message_too_long", "the message for users may hold " + strconv.Itoa(domain.MaxHaltMessage) + " bytes at most"
	case len(note) > domain.MaxHaltNote:
		return "note_too_long", "the note may hold " + strconv.Itoa(domain.MaxHaltNote) + " bytes at most"
	case back != nil && !back.After(h.now()):
		return "invalid_expected_back", "the time trading is expected back must be in the future"
	}
	return "", ""
}

// handleHalt halts. The body is optional, and so is everything in it: a halt
// with nothing said is an incident with the suggested message. Halting while
// halted changes nothing, and says so.
func (h *Handler) handleHalt(w http.ResponseWriter, r *http.Request) {
	var req haltRequest
	if !readBody(w, r, &req, true) {
		return
	}
	if req.Kind == "" {
		req.Kind = domain.HaltIncident
	}
	if !req.Kind.Valid() {
		envelope.Fail(w, http.StatusBadRequest, "invalid_kind", `kind must be "incident" or "maintenance"`)
		return
	}
	message, note := strings.TrimSpace(req.Message), strings.TrimSpace(req.Note)
	if code, text := h.checkTexts(message, note, req.ExpectedBack); code != "" {
		envelope.Fail(w, http.StatusBadRequest, code, text)
		return
	}
	au := staffFrom(r.Context())
	halt, started, err := h.halts.StartHalt(r.Context(), domain.NewHalt{
		Kind: req.Kind, Source: domain.HaltByStaff, Message: message, Note: note, ExpectedBack: req.ExpectedBack,
	}, au.ID)
	if err != nil {
		failed(w, "halting", err)
		return
	}
	if started {
		slog.Warn("platform halted", "kind", halt.Kind, "user_id", au.ID)
	}
	status, err := h.status(r.Context(), &halt)
	if err != nil {
		// The halt holds, which is what matters: only the count is missing.
		slog.Error("admin api: counting what waits", "error", err)
		status = HaltStatus{Halted: true, Halt: &halt}
	}
	envelope.OK(w, HaltReply{HaltStatus: status, Started: started})
}

type changeRequest struct {
	Message *string `json:"message"`
	Note    *string `json:"note"`
	// ExpectedBack is an RFC 3339 time, or "" to take the time away.
	ExpectedBack *string `json:"expected_back"`
	// Notify tells every user again.
	Notify bool `json:"notify"`
}

// handleChangeHalt changes the halt that holds.
func (h *Handler) handleChangeHalt(w http.ResponseWriter, r *http.Request) {
	var req changeRequest
	if !readBody(w, r, &req, false) {
		return
	}
	change := domain.HaltChange{Notify: req.Notify}
	var message, note string
	if req.Message != nil {
		message = strings.TrimSpace(*req.Message)
		change.Message = &message
	}
	if req.Note != nil {
		note = strings.TrimSpace(*req.Note)
		change.Note = &note
	}
	switch {
	case req.ExpectedBack == nil:
	case *req.ExpectedBack == "":
		change.ClearExpectedBack = true
	default:
		back, err := time.Parse(time.RFC3339, *req.ExpectedBack)
		if err != nil {
			envelope.Fail(w, http.StatusBadRequest, "invalid_expected_back",
				`expected_back must be an RFC 3339 time like 2027-01-02T15:00:00Z, or "" to take it away`)
			return
		}
		change.ExpectedBack = &back
	}
	if req.Message == nil && req.Note == nil && req.ExpectedBack == nil && !req.Notify {
		envelope.Fail(w, http.StatusBadRequest, "nothing_to_change", "name a message, a time, a note, or ask for users to be told again")
		return
	}
	if code, text := h.checkTexts(message, note, change.ExpectedBack); code != "" {
		envelope.Fail(w, http.StatusBadRequest, code, text)
		return
	}
	au := staffFrom(r.Context())
	halt, err := h.halts.ChangeHalt(r.Context(), change, au.ID)
	switch {
	case errors.Is(err, store.ErrNotHalted):
		envelope.Fail(w, http.StatusConflict, "not_halted", "trading is not halted, so there is no halt to change")
		return
	case err != nil:
		failed(w, "changing the halt", err)
		return
	}
	slog.Warn("platform halt changed", "notified", req.Notify, "user_id", au.ID)
	status, err := h.status(r.Context(), &halt)
	if err != nil {
		failed(w, "counting what waits", err)
		return
	}
	envelope.OK(w, status)
}

// handleResume ends the halt. Resuming what is not halted changes nothing.
func (h *Handler) handleResume(w http.ResponseWriter, r *http.Request) {
	au := staffFrom(r.Context())
	ended, err := h.halts.EndHalt(r.Context(), au.ID)
	if err != nil {
		failed(w, "resuming", err)
		return
	}
	if ended != nil {
		slog.Warn("platform resumed", "user_id", au.ID)
	}
	status, err := h.status(r.Context(), nil)
	if err != nil {
		// Trading is on again, which is what matters: only the count is missing.
		slog.Error("admin api: counting what waits", "error", err)
		status = HaltStatus{}
	}
	envelope.OK(w, ResumeReply{HaltStatus: status, Resumed: ended != nil, Ended: ended})
}

// handleListHalts serves the halts, the latest first.
func (h *Handler) handleListHalts(w http.ResponseWriter, r *http.Request) {
	limit := defaultHalts
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHalts {
			envelope.Fail(w, http.StatusBadRequest, "invalid_limit", "limit must be 1 to "+strconv.Itoa(maxHalts))
			return
		}
		limit = n
	}
	halts, err := h.halts.Halts(r.Context(), limit)
	if err != nil {
		failed(w, "listing the halts", err)
		return
	}
	envelope.OK(w, halts)
}
