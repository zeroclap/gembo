package gembocli

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"strings"
	"time"
)

// A session is what "auth login" keeps: the token the API issued, for the API
// that issued it (issue #108). The sessions of one program live in one file in
// gembo's config directory, keyed by the API's address, so that a token is only
// ever sent to the API it came from. gembo-admin keeps a file of its own. A name for an API (apis.go) is not part of the key:
// pointing a name elsewhere takes no token with it.
//
// The file holds a bearer token that can halt trading and close positions, so it
// is a privateFile. The token lives as long as the API says (24 hours, no
// refresh): it is a convenience for the day's work, not an identity that
// outlasts it.
const (
	sessionsFileName = "sessions.json"
	// adminSessionsFileName is gembo-admin's.
	adminSessionsFileName = "admin-sessions.json"
	sessionsVersion       = 1
)

// session is one stored sign-in.
type session struct {
	Email string `json:"email"`
	Token string `json:"token"`
	// ExpiresAt is the end of the token's life as the token states it. Zero when
	// it states none.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	SavedAt   time.Time `json:"saved_at"`
}

// expired is whether the token is known to be dead at now. A token that states
// no expiry is never known to be.
func (s session) expired(now time.Time) bool {
	return !s.ExpiresAt.IsZero() && !now.Before(s.ExpiresAt)
}

// sessionFile is the whole file: one session per API address.
type sessionFile struct {
	Version  int                `json:"version"`
	Sessions map[string]session `json:"sessions"`
}

func newSessionFile() *sessionFile {
	return &sessionFile{Version: sessionsVersion, Sessions: map[string]session{}}
}

// sessionKey is the address a session is kept under: the API's scheme, host and
// path as parseAPIURL left them, so that "HTTPS://Gembo.Example/" and
// "https://gembo.example" are one API.
func sessionKey(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.EscapedPath()
}

// sessionStore is the directory holding the sessions file of a program.
type sessionStore struct {
	dir  string
	prog *program
}

func (s *sessionStore) file() privateFile {
	return privateFile{dir: s.dir, name: s.prog.sessions, what: "sessions file",
		ifRead: "sign in again if others may have read it"}
}

func (s *sessionStore) path() string { return s.file().path() }

// load reads the file. A file that does not exist is an empty one. A file that
// is unreadable, too open, corrupt or from a newer build is an error, and
// nothing replaces it: another API's session in it is not ours to lose.
func (s *sessionStore) load() (*sessionFile, error) {
	raw, err := s.file().read()
	if errors.Is(err, fs.ErrNotExist) {
		return newSessionFile(), nil
	}
	if err != nil {
		return nil, err
	}
	var file sessionFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("sessions file %s is not valid JSON (%v): fix it, or remove it and sign in again", s.path(), err)
	}
	if file.Version != sessionsVersion {
		return nil, fmt.Errorf("sessions file %s is version %d, this %[4]s reads version %[3]d: use the %[4]s that wrote it, or remove the file", s.path(), file.Version, sessionsVersion, s.prog.name)
	}
	if file.Sessions == nil {
		file.Sessions = map[string]session{}
	}
	return &file, nil
}

// save writes the file. A file with no session left is removed instead.
func (s *sessionStore) save(file *sessionFile) error {
	if len(file.Sessions) == 0 {
		return s.remove()
	}
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode sessions: %w", err)
	}
	return s.file().write(raw)
}

// remove deletes the file. A file that is not there is already removed.
func (s *sessionStore) remove() error { return s.file().remove() }

// tokenExpiry reads the expiry a JWT states about itself. It does not verify
// the signature, since the CLI has no key: the answer is only used to say when
// a session ends and to not send a token that says it is dead. The API decides
// whether a token is good.
func tokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == nil {
		return time.Time{}, false
	}
	// NumericDate may have a fraction. Anything outside 1970..9999 is not a time
	// the API wrote.
	if exp := *claims.Exp; math.IsNaN(exp) || exp <= 0 || exp >= 253402300800 {
		return time.Time{}, false
	}
	return time.Unix(int64(*claims.Exp), 0).UTC(), true
}
