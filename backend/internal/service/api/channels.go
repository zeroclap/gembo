package api

// Where a user's notifications are pushed (issue #358, design in #350): the
// webhooks of the signed-in user alone. The API stores them, encrypted with the
// key of webhooks, and never calls one: notifier does, and a test is a
// notification it delivers like any other.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// maxDestinations is the most a user may have.
	maxDestinations = 10
	maxNameLength   = 64
	maxTopics       = 20
)

// secretBox encrypts and opens what a destination holds.
type secretBox interface {
	Encrypt(value string) (string, error)
	Decrypt(value string) (string, error)
}

// WithChannels lets users add webhooks: box encrypts their addresses with the
// key of webhooks, and policy says which may be added. Without it the routes of
// the channels answer 503.
func WithChannels(box secretBox, policy webhook.Policy) HandlerOption {
	return func(h *Handler) { h.channelBox, h.webhookPolicy = box, policy }
}

type createDestinationRequest struct {
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	MinSeverity string   `json:"min_severity"`
	Topics      []string `json:"topics"`
	Minimal     bool     `json:"minimal"`
}

// updateDestinationRequest changes what is given and keeps the rest.
type updateDestinationRequest struct {
	Name         *string   `json:"name"`
	Enabled      *bool     `json:"enabled"`
	MinSeverity  *string   `json:"min_severity"`
	Topics       *[]string `json:"topics"`
	Minimal      *bool     `json:"minimal"`
	URL          *string   `json:"url"`
	RotateSecret bool      `json:"rotate_secret"`
}

// destinationReply is a destination, with its signing secret when it was just
// made: it is never served again.
type destinationReply struct {
	domain.Destination
	Secret string `json:"secret,omitempty"`
}

// testReply is the notification a test made, which holds how its delivery goes.
type testReply struct {
	NotificationID string `json:"notification_id"`
}

func (h *Handler) requireChannels(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	au, ok := h.requireNotificationStore(w, r)
	if ok && h.channelBox == nil {
		writeErr(w, http.StatusServiceUnavailable, "channels_unavailable",
			"webhooks need NOTIFICATIONS_ENCRYPTION_KEY_BASE64 to be set on the API")
		return au, false
	}
	return au, ok
}

// destinationName is name as it may be stored.
func destinationName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", errors.New("a channel needs a name")
	case len(name) > maxNameLength:
		return "", fmt.Errorf("a name has at most %d bytes", maxNameLength)
	case strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }):
		return "", errors.New("a name holds no control characters")
	}
	return name, nil
}

func minSeverity(value string) (domain.Severity, error) {
	s := domain.Severity(value)
	if s == "" {
		return domain.SeverityInfo, nil
	}
	if !s.Valid() {
		return "", fmt.Errorf("min_severity must be %s, %s or %s",
			domain.SeverityCritical, domain.SeverityWarning, domain.SeverityInfo)
	}
	return s, nil
}

func topicPatterns(patterns []string) ([]string, error) {
	out := []string{}
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if err := notify.CheckTopicPattern(p); err != nil {
			return nil, err
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) > maxTopics {
		return nil, fmt.Errorf("at most %d topics", maxTopics)
	}
	return out, nil
}

// sealWebhook checks an address and encrypts it with a secret.
func (h *Handler) sealWebhook(address, secret string) (settings, target string, err error) {
	u, err := h.webhookPolicy.CheckURL(address)
	if err != nil {
		return "", "", badDestination{err}
	}
	plain, err := domain.WebhookSettings{URL: u.String(), Secret: secret}.Encode()
	if err != nil {
		return "", "", err
	}
	settings, err = h.channelBox.Encrypt(plain)
	if err != nil {
		return "", "", err
	}
	return settings, webhook.Hint(u), nil
}

// badDestination is a request that says something a destination cannot be, as
// opposed to a failure of the API's own.
type badDestination struct{ err error }

func (b badDestination) Error() string { return b.err.Error() }

func writeDestinationError(w http.ResponseWriter, what string, err error) {
	var bad badDestination
	if errors.As(err, &bad) {
		writeErr(w, http.StatusBadRequest, "invalid_destination", bad.Error())
		return
	}
	slog.Error(what, "error", err)
	writeErr(w, http.StatusInternalServerError, "internal", "failed to "+what)
}

func decodeDestination(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(into); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return false
	}
	return true
}

func (h *Handler) handleListDestinations(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireChannels(w, r)
	if !ok {
		return
	}
	list, err := h.notifications.ListDestinations(r.Context(), au.ID)
	if err != nil {
		slog.Error("list channels", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to list the channels")
		return
	}
	writeOK(w, list)
}

func (h *Handler) handleCreateDestination(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireChannels(w, r)
	if !ok {
		return
	}
	var req createDestinationRequest
	if !decodeDestination(w, r, &req) {
		return
	}
	d, secret, err := h.newDestination(au.ID, req)
	if err != nil {
		writeDestinationError(w, "add the channel", err)
		return
	}
	err = h.notifications.CreateDestination(r.Context(), d, maxDestinations)
	switch {
	case errors.Is(err, store.ErrTooManyDestinations):
		writeErr(w, http.StatusConflict, "too_many_destinations",
			fmt.Sprintf("at most %d channels: remove one first", maxDestinations))
	case err != nil:
		writeDestinationError(w, "add the channel", err)
	default:
		writeOK(w, destinationReply{Destination: *d, Secret: secret})
	}
}

// newDestination is the destination a request adds, and its signing secret.
func (h *Handler) newDestination(userID string, req createDestinationRequest) (*domain.Destination, string, error) {
	kind := domain.ChannelKind(req.Kind)
	if kind == "" {
		kind = domain.ChannelWebhook
	}
	if kind != domain.ChannelWebhook {
		return nil, "", badDestination{fmt.Errorf("%q is not a kind of channel: only %s is", req.Kind, domain.ChannelWebhook)}
	}
	name, err := destinationName(req.Name)
	if err != nil {
		return nil, "", badDestination{err}
	}
	severity, err := minSeverity(req.MinSeverity)
	if err != nil {
		return nil, "", badDestination{err}
	}
	topics, err := topicPatterns(req.Topics)
	if err != nil {
		return nil, "", badDestination{err}
	}
	secret, err := webhook.NewSecret()
	if err != nil {
		return nil, "", err
	}
	settings, target, err := h.sealWebhook(req.URL, secret)
	if err != nil {
		return nil, "", err
	}
	return &domain.Destination{
		UserID: userID, Kind: kind, Name: name, Target: target, Settings: settings, Enabled: true,
		MinSeverity: severity, Topics: topics, Minimal: req.Minimal,
	}, secret, nil
}

// destination reads the user's destination of the request's id, and answers
// when there is none.
func (h *Handler) destination(w http.ResponseWriter, r *http.Request, userID string) (*domain.Destination, bool) {
	id := r.PathValue("id")
	var d *domain.Destination
	if uuidPattern.MatchString(id) {
		var err error
		if d, err = h.notifications.GetDestination(r.Context(), userID, id); err != nil {
			slog.Error("get channel", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal", "failed to read the channel")
			return nil, false
		}
	}
	if d == nil {
		writeErr(w, http.StatusNotFound, "not_found", "channel not found")
		return nil, false
	}
	return d, true
}

func (h *Handler) handleUpdateDestination(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireChannels(w, r)
	if !ok {
		return
	}
	var req updateDestinationRequest
	if !decodeDestination(w, r, &req) {
		return
	}
	d, ok := h.destination(w, r, au.ID)
	if !ok {
		return
	}
	patch, secret, err := h.destinationPatch(*d, req)
	if err != nil {
		writeDestinationError(w, "change the channel", err)
		return
	}
	updated, err := h.notifications.UpdateDestination(r.Context(), au.ID, d.ID, patch)
	switch {
	case err != nil:
		writeDestinationError(w, "change the channel", err)
	case updated == nil:
		writeErr(w, http.StatusNotFound, "not_found", "channel not found")
	default:
		writeOK(w, destinationReply{Destination: *updated, Secret: secret})
	}
}

// destinationPatch is what a request changes of d, and the new signing secret
// when it asks for one.
func (h *Handler) destinationPatch(d domain.Destination, req updateDestinationRequest) (store.DestinationPatch, string, error) {
	patch := store.DestinationPatch{Enabled: req.Enabled, Minimal: req.Minimal}
	if req.Name != nil {
		name, err := destinationName(*req.Name)
		if err != nil {
			return patch, "", badDestination{err}
		}
		patch.Name = &name
	}
	if req.MinSeverity != nil {
		severity, err := minSeverity(*req.MinSeverity)
		if err != nil {
			return patch, "", badDestination{err}
		}
		patch.MinSeverity = &severity
	}
	if req.Topics != nil {
		topics, err := topicPatterns(*req.Topics)
		if err != nil {
			return patch, "", badDestination{err}
		}
		patch.Topics = &topics
	}
	if req.URL == nil && !req.RotateSecret {
		return patch, "", nil
	}
	// The address and the secret are stored together, so the one kept is read.
	var held domain.WebhookSettings
	plain, err := h.channelBox.Decrypt(d.Settings)
	if err == nil {
		err = json.Unmarshal([]byte(plain), &held)
	}
	if err != nil {
		// A new address replaces what cannot be read, with a new secret.
		if req.URL == nil || !req.RotateSecret {
			return patch, "", badDestination{errors.New("the channel's address cannot be read: " +
				"give a new address and rotate the secret together")}
		}
	}
	secret := ""
	if req.RotateSecret {
		if secret, err = webhook.NewSecret(); err != nil {
			return patch, "", err
		}
		held.Secret = secret
	}
	if req.URL != nil {
		held.URL = *req.URL
	}
	settings, target, err := h.sealWebhook(held.URL, held.Secret)
	if err != nil {
		return patch, "", err
	}
	patch.Settings, patch.Target = &settings, &target
	return patch, secret, nil
}

func (h *Handler) handleDeleteDestination(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireChannels(w, r)
	if !ok {
		return
	}
	d, ok := h.destination(w, r, au.ID)
	if !ok {
		return
	}
	deleted, err := h.notifications.DeleteDestination(r.Context(), au.ID, d.ID)
	switch {
	case err != nil:
		writeDestinationError(w, "remove the channel", err)
	case !deleted:
		writeErr(w, http.StatusNotFound, "not_found", "channel not found")
	default:
		writeOK(w, destinationReply{Destination: *d})
	}
}

// handleTestDestination raises a notification for one destination, which
// notifier delivers. It says nothing of whether it arrived: the notification
// does.
func (h *Handler) handleTestDestination(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireChannels(w, r)
	if !ok {
		return
	}
	d, ok := h.destination(w, r, au.ID)
	if !ok {
		return
	}
	if !d.Enabled {
		writeErr(w, http.StatusConflict, "destination_disabled", "the channel is off: switch it on to test it")
		return
	}
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		writeDestinationError(w, "test the channel", err)
		return
	}
	n := notify.ChannelTest(*d, hex.EncodeToString(key), time.Now())
	if err := notify.Prepare(&n); err != nil {
		writeDestinationError(w, "test the channel", err)
		return
	}
	id, err := h.notifications.RaiseTest(r.Context(), d.ID, n)
	if err != nil {
		writeDestinationError(w, "test the channel", err)
		return
	}
	writeOK(w, testReply{NotificationID: id})
}
