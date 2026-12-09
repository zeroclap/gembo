package gembocli

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// A session is what "gembo auth login" keeps: the token the API issued, for the
// API that issued it (issue #108). Sessions live in one file in the user's
// config directory, keyed by the API's address, so that a token is only ever
// sent to the API it came from.
//
// The file holds a bearer token that can halt trading and close positions. It
// is created with mode 0600 in a 0700 directory and written by renaming a
// finished temporary file over it, so a crash leaves the old one whole. A file
// that other users can read is refused, as ssh does with a key: the token is
// already out, so the operator is told to take that back before it is used.
// The token lives as long as the API says (24 hours, no refresh): it is a
// convenience for the day's work, not an identity that outlasts it.
const (
	envConfigDir = "GEMBO_CONFIG_DIR"

	sessionsFileName = "sessions.json"
	sessionsVersion  = 1

	// maxSessionsFileBytes bounds what is read, so that a wrong file at that
	// path cannot fill memory.
	maxSessionsFileBytes = 1 << 20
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

// sessionStore is the directory holding the sessions file.
type sessionStore struct{ dir string }

func (s *sessionStore) path() string { return filepath.Join(s.dir, sessionsFileName) }

// load reads the file. A file that does not exist is an empty one. A file that
// is unreadable, too open, corrupt or from a newer gembo is an error, and
// nothing replaces it: another API's session in it is not ours to lose.
func (s *sessionStore) load() (*sessionFile, error) {
	f, err := os.Open(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return newSessionFile(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("open sessions file: %w", err)
	}
	defer func() { _ = f.Close() }()

	// The mode is read from the open file, not from its path, so that it cannot
	// be swapped between the check and the read.
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat sessions file %s: %w", s.path(), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("sessions file %s is not a regular file", s.path())
	}
	// Windows has no group or other bits to read.
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return nil, fmt.Errorf("sessions file %s can be read by other users (mode %04o): run chmod 600 %s, and sign in again if others may have read it", s.path(), perm, s.path())
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSessionsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read sessions file %s: %w", s.path(), err)
	}
	if len(raw) > maxSessionsFileBytes {
		return nil, fmt.Errorf("sessions file %s is larger than %d bytes: it is not a sessions file", s.path(), maxSessionsFileBytes)
	}
	var file sessionFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("sessions file %s is not valid JSON (%v): fix it, or remove it and sign in again", s.path(), err)
	}
	if file.Version != sessionsVersion {
		return nil, fmt.Errorf("sessions file %s is version %d, this gembo reads version %d: use the gembo that wrote it, or remove the file", s.path(), file.Version, sessionsVersion)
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
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create sessions directory: %w", err)
	}
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode sessions: %w", err)
	}
	// CreateTemp makes the file 0600, and it is renamed over the real one only
	// once it is whole and on disk.
	tmp, err := os.CreateTemp(s.dir, "sessions-*.tmp")
	if err != nil {
		return fmt.Errorf("create sessions file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func(cause error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return cause
	}
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return cleanup(fmt.Errorf("protect sessions file: %w", err))
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		return cleanup(fmt.Errorf("write sessions file: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(fmt.Errorf("write sessions file: %w", err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("write sessions file: %w", err)
	}
	if err := os.Rename(tmpName, s.path()); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace sessions file: %w", err)
	}
	return nil
}

// remove deletes the file. A file that is not there is already removed.
func (s *sessionStore) remove() error {
	if err := os.Remove(s.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove sessions file: %w", err)
	}
	return nil
}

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
