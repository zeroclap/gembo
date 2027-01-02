package gembocli

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mustParseURL(t *testing.T, raw string) string {
	t.Helper()
	u, err := parseAPIURL(raw)
	if err != nil {
		t.Fatalf("parseAPIURL(%q): %v", raw, err)
	}
	return sessionKey(u)
}

// One API is one key, however it was typed, and two APIs are never one.
func TestSessionKeyIsTheAPIAndNothingElse(t *testing.T) {
	same := [][2]string{
		{"https://gembo.example.com", "HTTPS://Gembo.Example.COM/"},
		{"http://localhost:8080", "http://LOCALHOST:8080///"},
		{"https://gembo.example.com/gembo", "https://gembo.example.com/gembo/"},
		{"https://gembo.example.com", "https://gembo.example.com?x=1#frag"},
	}
	for _, p := range same {
		if a, b := mustParseURL(t, p[0]), mustParseURL(t, p[1]); a != b {
			t.Errorf("%q and %q are keyed %q and %q, want one key", p[0], p[1], a, b)
		}
	}
	different := [][2]string{
		{"http://localhost:8080", "http://localhost:8081"},
		{"http://localhost:8080", "http://127.0.0.1:8080"},
		{"https://gembo.example.com", "https://gembo.example.com/gembo"},
		{"https://gembo.example.com", "https://gembo.example.org"},
		// A token for the plain-http tunnel is not for the same host over https.
		{"http://localhost:8080", "https://localhost:8080"},
	}
	for _, p := range different {
		if a, b := mustParseURL(t, p[0]), mustParseURL(t, p[1]); a == b {
			t.Errorf("%q and %q share the key %q: a token would go to the wrong API", p[0], p[1], a)
		}
	}
}

func TestTokenExpiryIsReadFromTheTokenWithoutVerifyingIt(t *testing.T) {
	exp := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	got, ok := tokenExpiry(fakeJWT(exp))
	if !ok || !got.Equal(exp) {
		t.Fatalf("tokenExpiry = %v, %v, want %v", got, ok, exp)
	}

	payload := func(json string) string {
		return "h." + base64.RawURLEncoding.EncodeToString([]byte(json)) + ".s"
	}
	for name, token := range map[string]string{
		"not a JWT":           "token-from-somewhere",
		"two parts":           "a.b",
		"four parts":          "a.b.c.d",
		"payload not base64":  "h.!!!.s",
		"payload not JSON":    payload("not json"),
		"no exp":              payload(`{"sub":"u"}`),
		"exp is a string":     payload(`{"exp":"tomorrow"}`),
		"exp is zero":         payload(`{"exp":0}`),
		"exp is negative":     payload(`{"exp":-5}`),
		"exp is past year 9k": payload(`{"exp":1e12}`),
		"empty":               "",
	} {
		if got, ok := tokenExpiry(token); ok {
			t.Errorf("%s: tokenExpiry = %v, want none", name, got)
		}
	}

	// NumericDate may have a fraction, and base64 may be padded.
	frac := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1800000000.75}`)) + ".s"
	if got, ok := tokenExpiry(frac); !ok || got.Unix() != 1800000000 {
		t.Errorf("fractional exp = %v, %v", got, ok)
	}
	padded := "h." + base64.URLEncoding.EncodeToString([]byte(`{"exp":1800000000}`)) + ".s"
	if got, ok := tokenExpiry(padded); !ok || got.Unix() != 1800000000 {
		t.Errorf("padded payload = %v, %v", got, ok)
	}
}

func TestASessionEndsAtItsExpiryAndNotBefore(t *testing.T) {
	end := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s := session{ExpiresAt: end}
	if s.expired(end.Add(-time.Nanosecond)) {
		t.Error("expired just before it ends")
	}
	if !s.expired(end) {
		t.Error("not expired at the moment it ends")
	}
	if (session{}).expired(end.Add(1000 * time.Hour)) {
		t.Error("a token that states no end was taken for an ended one")
	}
}

func newStore(t *testing.T) *sessionStore {
	t.Helper()
	return &sessionStore{dir: filepath.Join(t.TempDir(), "gembo"), prog: gemboProgram()}
}

func TestSaveAndLoadRoundTripAndLeaveNothingElseBehind(t *testing.T) {
	st := newStore(t)
	file := newSessionFile()
	file.Sessions["http://localhost:8080"] = session{Email: testEmail, Token: testToken, ExpiresAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC), SavedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	got, err := st.load()
	if err != nil {
		t.Fatal(err)
	}
	if s := got.Sessions["http://localhost:8080"]; s.Token != testToken || s.Email != testEmail || !s.ExpiresAt.Equal(file.Sessions["http://localhost:8080"].ExpiresAt) {
		t.Fatalf("loaded %+v", got)
	}

	// The temporary file is renamed over the real one, so nothing but the file
	// is left, and a second save replaces the first whole.
	file.Sessions["https://gembo.example.com"] = session{Email: "b@example.test", Token: "t2"}
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != sessionsFileName {
		t.Fatalf("directory holds %v, want only %s", entries, sessionsFileName)
	}
}

func TestTheSessionsFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no mode bits")
	}
	st := newStore(t)
	file := newSessionFile()
	file.Sessions["http://localhost:8080"] = session{Token: testToken}
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{st.dir: 0o700, st.path(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %04o, want %04o", path, info.Mode().Perm(), want)
		}
	}
}

// A file that someone made readable is not used: the token in it is already
// out, and the operator is told so, with the command that undoes it.
func TestAFileOtherUsersCanReadIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no mode bits")
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o666, 0o660} {
		st := newStore(t)
		file := newSessionFile()
		file.Sessions["http://localhost:8080"] = session{Token: testToken}
		if err := st.save(file); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(st.path(), mode); err != nil {
			t.Fatal(err)
		}
		_, err := st.load()
		if err == nil {
			t.Fatalf("mode %04o: the file was read", mode)
		}
		mustContain(t, fmt.Sprintf("error for %04o", mode), err.Error(), "chmod 600", st.path())
		mustNotContain(t, "error", err.Error(), testToken)
	}
	// Stricter is fine.
	st := newStore(t)
	file := newSessionFile()
	file.Sessions["http://localhost:8080"] = session{Token: testToken}
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(st.path(), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := st.load(); err != nil {
		t.Fatalf("a read-only private file was refused: %v", err)
	}
}

func TestAFileThatIsNotASessionsFileIsAnError(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":      "this is not json",
		"newer version": `{"version": 2, "sessions": {}}`,
		"no version":    `{"sessions": {}}`,
		"empty":         "",
	} {
		st := newStore(t)
		if err := os.MkdirAll(st.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(st.path(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := st.load()
		if err == nil {
			t.Errorf("%s: loaded", name)
			continue
		}
		mustContain(t, name+" error", err.Error(), st.path())
	}
}

func TestADirectoryAtThePathIsNotAFile(t *testing.T) {
	st := newStore(t)
	if err := os.MkdirAll(st.path(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.load(); err == nil {
		t.Fatal("a directory was read as the sessions file")
	}
}

func TestAHugeFileIsNotReadWhole(t *testing.T) {
	st := newStore(t)
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	big := `{"version":1,"sessions":{},"pad":"` + strings.Repeat("x", maxPrivateFileBytes) + `"}`
	if err := os.WriteFile(st.path(), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := st.load()
	if err == nil {
		t.Fatal("a file over the limit was read")
	}
	mustContain(t, "error", err.Error(), "larger than")
}

func TestNoFileIsNoSessionsAndSavingNoneRemovesTheFile(t *testing.T) {
	st := newStore(t)
	got, err := st.load()
	if err != nil || len(got.Sessions) != 0 {
		t.Fatalf("load of a missing file = %+v, %v", got, err)
	}
	file := newSessionFile()
	file.Sessions["http://localhost:8080"] = session{Token: testToken}
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	delete(file.Sessions, "http://localhost:8080")
	if err := st.save(file); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.path()); !os.IsNotExist(err) {
		t.Fatalf("a file with no session in it was kept: %v", err)
	}
	if err := st.remove(); err != nil {
		t.Fatalf("removing a missing file: %v", err)
	}
}
