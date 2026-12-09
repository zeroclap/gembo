package gembocli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// "gembo auth" signs in once and keeps the session (issue #108), the way gcloud
// and gh do. Every other command then finds its token without being told: see
// resolve for the order.

const authUsage = `Usage:
  gembo auth login [-email EMAIL] [-password-stdin]  sign in to the API and keep the session
  gembo auth status                                  who is signed in to the API, and until when
  gembo auth logout [-all] [-everywhere]             end the stored token at the API, and forget it
`

// legacy sign-in variables, which are no longer read. They are only named so
// that a script that still sets them is told why it is not signed in.
const (
	legacyEnvEmail    = "GEMBO_EMAIL"
	legacyEnvPassword = "GEMBO_PASSWORD"
)

func (a *app) auth(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("auth needs a subcommand\n\n%s", authUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "login":
		return a.authLogin(ctx, rest)
	case "status":
		return a.authStatus(ctx, rest)
	case "logout":
		return a.authLogout(ctx, rest)
	}
	return usagef("unknown auth subcommand %q\n\n%s", sub, authUsage)
}

// credSource is where a run's token comes from.
type credSource string

const (
	sourceNone    credSource = "none"
	sourceEnv     credSource = "environment"
	sourceSession credSource = "session"
)

// credential is how a run signs in to one API.
type credential struct {
	source  credSource
	token   string
	session session // the stored one, when source is sourceSession
}

// store is the sessions directory, or nil when this process has nowhere to keep
// one (a test or an embedder that gave no config directory).
func (a *app) store() (*sessionStore, error) {
	if dir := strings.TrimSpace(a.p.Getenv(envConfigDir)); dir != "" {
		// A relative path would keep a token in whatever directory this ran in,
		// a repository's say.
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("%s must be an absolute path, not %q", envConfigDir, dir)
		}
		return &sessionStore{dir: dir}, nil
	}
	if a.p.UserConfigDir == nil {
		return nil, nil
	}
	base, err := a.p.UserConfigDir()
	if err != nil {
		return nil, fmt.Errorf("find a place to keep sessions (set %s to one): %w", envConfigDir, err)
	}
	return &sessionStore{dir: filepath.Join(base, "gembo")}, nil
}

// mustStore is store for a command that cannot work without one.
func (a *app) mustStore() (*sessionStore, error) {
	s, err := a.store()
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("no place to keep a session: set %s to an absolute directory", envConfigDir)
	}
	return s, nil
}

// resolve finds how this run signs in to the API at base, in this order:
//
//  1. GEMBO_TOKEN, a token the API issued: for scripts and CI, as GH_TOKEN is
//     for gh. It wins so that a script is never signed in as someone else.
//  2. The session "gembo auth login" stored for this API's address.
//
// It does not judge whether the token still works: an expired session is
// returned as it is, and callers decide what that means.
func (a *app) resolve(base *url.URL) (credential, error) {
	if token := strings.TrimSpace(a.p.Getenv(envToken)); token != "" {
		return credential{source: sourceEnv, token: token}, nil
	}
	store, err := a.store()
	if err != nil {
		return credential{}, err
	}
	if store == nil {
		return credential{source: sourceNone}, nil
	}
	file, err := store.load()
	if err != nil {
		return credential{}, err
	}
	s, ok := file.Sessions[sessionKey(base)]
	if !ok || s.Token == "" {
		return credential{source: sourceNone}, nil
	}
	return credential{source: sourceSession, token: s.Token, session: s}, nil
}

// loginCommand is the command that signs in to the API at base, for an error
// to tell the operator.
func loginCommand(base *url.URL) string {
	key := sessionKey(base)
	if key == defaultAPIURL {
		return "gembo auth login"
	}
	return "gembo -api " + clean(key) + " auth login"
}

// notSignedIn is the error of a run that has no token.
func (a *app) notSignedIn(base *url.URL) error {
	msg := fmt.Sprintf("not signed in to %s: run %q, or set %s", sessionKey(base), loginCommand(base), envToken)
	if a.p.Getenv(legacyEnvEmail) != "" || a.p.Getenv(legacyEnvPassword) != "" {
		msg += fmt.Sprintf("\n(%s and %s are no longer read: sign in with \"gembo auth login\")", legacyEnvEmail, legacyEnvPassword)
	}
	return errors.New(msg)
}

// sessionEnded is the error of a stored session whose token says it is dead.
// Nothing is sent with it.
func (a *app) sessionEnded(base *url.URL, s session) error {
	return fmt.Errorf("the session for %s ended %s (%s): run %q", sessionKey(base), ts(s.ExpiresAt), relTime(s.ExpiresAt, a.now()), loginCommand(base))
}

// withSignInHint tells the operator what to do about a 401, which is the API
// not accepting the token this run sent.
func (a *app) withSignInHint(err error) error {
	var ae *APIError
	if a.client == nil || !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		return err
	}
	switch a.cred.source {
	case sourceSession:
		return fmt.Errorf("%w\nthe API does not accept the stored session: run %q", err, loginCommand(a.client.base))
	case sourceEnv:
		return fmt.Errorf("%w\nthe API does not accept the token in %s", err, envToken)
	}
	return err
}

// relTime says how far t is from now: "in 23h 59m" or "2h 5m ago".
func relTime(t, now time.Time) string {
	d := t.Sub(now)
	if d >= 0 {
		return "in " + spanText(d)
	}
	return spanText(-d) + " ago"
}

// spanText is a duration in the one or two units that matter at that size.
func spanText(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
	}
	d = d.Round(time.Minute)
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h >= 24:
		return fmt.Sprintf("%dd %dh", h/24, h%24)
	case h >= 1:
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

// ---- login ----

const loginDescription = `Sign in to the API and keep the session in the user's config directory, for
every other command to use. The password is asked for without echo, and is
sent only to the API. The API's token lasts 24 hours: sign in again after it.

For a script, -email and -password-stdin take them without a terminal:
  printf '%s\n' "$PASSWORD" | gembo auth login -email me@example.com -password-stdin
`

type loginResult struct {
	API       string    `json:"api"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func (a *app) authLogin(ctx context.Context, args []string) error {
	var email string
	var passwordStdin bool
	fs := a.flags("auth login", "gembo auth login [-email EMAIL] [-password-stdin]", loginDescription)
	fs.StringVar(&email, "email", "", "the account's email; asked for when left out")
	fs.BoolVar(&passwordStdin, "password-stdin", false, "read the password from the first line of standard input; needs -email")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usagef("auth login takes no arguments, got %q", rest[0])
	}
	if passwordStdin && strings.TrimSpace(email) == "" {
		return usagef("-password-stdin needs -email")
	}
	// Everything that can fail without the operator's password fails before it
	// is asked for.
	base, err := parseAPIURL(a.apiURL)
	if err != nil {
		return err
	}
	store, err := a.mustStore()
	if err != nil {
		return err
	}
	if _, err := store.load(); err != nil {
		return err
	}

	email, password, err := a.loginCredentials(email, passwordStdin)
	if err != nil {
		return err
	}
	c := newClient(base, a.timeout)
	if err := c.login(ctx, email, password); err != nil {
		return err
	}

	now := a.now()
	s := session{Email: email, Token: c.token, SavedAt: now.UTC()}
	if exp, ok := tokenExpiry(c.token); ok {
		// A token that is dead on arrival is a wrong clock here, and a session
		// that every command would refuse is worse than none.
		if !now.Before(exp) {
			return fmt.Errorf("the API issued a token that ended %s, which is before now on this machine (%s): check this machine's clock", ts(exp), ts(now))
		}
		s.ExpiresAt = exp
	}
	// The file is read again so that a sign-in to another API, made while the
	// password was being typed, is not lost.
	file, err := store.load()
	if err != nil {
		return err
	}
	file.Sessions[sessionKey(base)] = s
	if err := store.save(file); err != nil {
		return err
	}

	if a.asJSON {
		return a.emit(loginResult{API: sessionKey(base), Email: email, ExpiresAt: s.ExpiresAt})
	}
	a.printf("Signed in to %s as %s.\n", sessionKey(base), clean(email))
	if s.ExpiresAt.IsZero() {
		a.println("The token states no end: sign in again when the API stops accepting it.")
	} else {
		a.printf("The session ends %s (%s): sign in again then.\n", ts(s.ExpiresAt), relTime(s.ExpiresAt, now))
	}
	if strings.TrimSpace(a.p.Getenv(envToken)) != "" {
		a.eprintf("note: %s is set in this environment and is used instead of this session: unset it to use the session\n", envToken)
	}
	return nil
}

// loginCredentials gets the email and password, from the terminal or from
// stdin, and never from the environment or a flag that would keep the password.
func (a *app) loginCredentials(email string, passwordStdin bool) (string, string, error) {
	email = strings.TrimSpace(email)
	var password string
	switch {
	case passwordStdin:
		line, err := a.readLine()
		if err != nil {
			return "", "", fmt.Errorf("read password from standard input: %w", err)
		}
		password = line
	case a.p.ReadPassword != nil:
		if email == "" {
			a.eprint("Email: ")
			line, err := a.readLine()
			if err != nil {
				return "", "", fmt.Errorf("read email: %w", err)
			}
			email = strings.TrimSpace(line)
		}
		a.eprint("Password: ")
		pw, err := a.p.ReadPassword()
		a.eprintln()
		if err != nil {
			return "", "", fmt.Errorf("read password: %w", err)
		}
		password = pw
	default:
		return "", "", usagef("standard input is not a terminal: pass -email and -password-stdin")
	}
	if email == "" {
		return "", "", errors.New("no email given")
	}
	if password == "" {
		return "", "", errors.New("no password given")
	}
	return email, password, nil
}

// readLine reads one line of stdin without its line ending. A last line with
// no ending still counts; nothing at all is an error.
func (a *app) readLine() (string, error) {
	line, err := a.stdin.ReadString('\n')
	if line == "" && err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// ---- status ----

// authReport is what "auth status" says about the API in use.
type authReport struct {
	API       string         `json:"api"`
	SignedIn  bool           `json:"signed_in"`
	Source    credSource     `json:"source"`
	Email     string         `json:"email,omitempty"`
	ExpiresAt time.Time      `json:"expires_at,omitzero"`
	CanResume *bool          `json:"can_resume,omitempty"`
	Problem   string         `json:"problem,omitempty"`
	Others    []otherSession `json:"other_sessions,omitempty"`
}

// otherSession is a stored session for an API that this run is not using.
type otherSession struct {
	API       string    `json:"api"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Ended     bool      `json:"ended"`
}

func (a *app) authStatus(ctx context.Context, args []string) error {
	fs := a.flags("auth status", "gembo auth status", "Show who is signed in to the API this run would use, and until when, and ask\nthe API whether it still accepts the session. Exits 1 unless it does.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usagef("auth status takes no arguments, got %q", rest[0])
	}
	base, err := parseAPIURL(a.apiURL)
	if err != nil {
		return err
	}
	cred, err := a.resolve(base)
	if err != nil {
		return err
	}
	now := a.now()
	rep := authReport{API: sessionKey(base), Source: cred.source}
	if exp, ok := tokenExpiry(cred.token); ok {
		rep.ExpiresAt = exp
	}

	switch {
	case cred.source == sourceNone:
		rep.Problem = fmt.Sprintf("not signed in: run %q", loginCommand(base))
	case cred.source == sourceSession && cred.session.expired(now):
		rep.Email, rep.ExpiresAt = cred.session.Email, cred.session.ExpiresAt
		rep.Problem = fmt.Sprintf("the session ended %s (%s): run %q", ts(rep.ExpiresAt), relTime(rep.ExpiresAt, now), loginCommand(base))
	default:
		if cred.source == sourceSession {
			rep.Email, rep.ExpiresAt = cred.session.Email, cred.session.ExpiresAt
		}
		a.checkWithAPI(ctx, base, cred, &rep)
	}
	rep.Others = a.otherSessions(base, now)

	if a.asJSON {
		if err := a.emit(rep); err != nil {
			return err
		}
	} else {
		a.renderStatus(rep, now)
	}
	if !rep.SignedIn {
		return errReported
	}
	return nil
}

// checkWithAPI asks the API whether it accepts the token, with a request that
// reads the signed-in user and nothing else. The answer is the API's: a token
// can look fine here and still be refused, after its signing key was changed.
func (a *app) checkWithAPI(ctx context.Context, base *url.URL, cred credential, rep *authReport) {
	c := newClient(base, a.timeout)
	c.token = cred.token
	raw, err := c.call(ctx, http.MethodGet, "/v1/account", nil, nil)
	var ae *APIError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusUnauthorized:
		// The API's own words say why: an ended or wrongly signed token, or an
		// account that is gone.
		if cred.source == sourceEnv {
			rep.Problem = fmt.Sprintf("the API does not accept the token in %s (%s)", envToken, clean(ae.Message))
		} else {
			rep.Problem = fmt.Sprintf("the API does not accept the stored session (%s): run %q", clean(ae.Message), loginCommand(base))
		}
		return
	case err != nil:
		rep.Problem = fmt.Sprintf("could not ask the API whether it accepts the session: %s", clean(err.Error()))
		return
	}
	var account struct {
		Email     string `json:"email"`
		CanResume bool   `json:"can_resume"`
	}
	if err := json.Unmarshal(raw, &account); err != nil || account.Email == "" {
		rep.Problem = "the API accepted the token but its reply names no user"
		return
	}
	rep.SignedIn, rep.Email, rep.CanResume = true, account.Email, &account.CanResume
}

// otherSessions lists the stored sessions of the APIs that are not in use. A
// file that cannot be read is not repeated here: resolve has already said so.
func (a *app) otherSessions(base *url.URL, now time.Time) []otherSession {
	store, err := a.store()
	if err != nil || store == nil {
		return nil
	}
	file, err := store.load()
	if err != nil {
		return nil
	}
	var out []otherSession
	for key, s := range file.Sessions {
		if key == sessionKey(base) {
			continue
		}
		out = append(out, otherSession{API: key, Email: s.Email, ExpiresAt: s.ExpiresAt, Ended: s.expired(now)})
	}
	slices.SortFunc(out, func(x, y otherSession) int { return strings.Compare(x.API, y.API) })
	return out
}

func (a *app) renderStatus(rep authReport, now time.Time) {
	var buf strings.Builder
	fmt.Fprintf(&buf, "API         %s\n", rep.API)
	if rep.SignedIn {
		how := "stored session"
		if rep.Source == sourceEnv {
			how = envToken
		}
		fmt.Fprintf(&buf, "Signed in   yes, as %s (%s)\n", clean(rep.Email), how)
		if rep.ExpiresAt.IsZero() {
			fmt.Fprintf(&buf, "Ends        not stated by the token\n")
		} else {
			fmt.Fprintf(&buf, "Ends        %s (%s)\n", ts(rep.ExpiresAt), relTime(rep.ExpiresAt, now))
		}
	} else {
		// A problem already says when a session ended.
		fmt.Fprintf(&buf, "Signed in   NO: %s\n", rep.Problem)
	}
	if rep.CanResume != nil {
		fmt.Fprintf(&buf, "Can resume  %s\n", yesNo(*rep.CanResume))
	}
	if len(rep.Others) > 0 {
		fmt.Fprintf(&buf, "\nOther stored sessions:\n")
		for _, o := range rep.Others {
			state := "ends " + relTime(o.ExpiresAt, now)
			switch {
			case o.Ended:
				state = "ended " + relTime(o.ExpiresAt, now)
			case o.ExpiresAt.IsZero():
				state = "no end stated"
			}
			fmt.Fprintf(&buf, "  %s  %s  %s\n", clean(o.API), clean(o.Email), state)
		}
	}
	a.print(buf.String())
}

// ---- logout ----

// tokenFate is what became of a token that a logout forgot.
type tokenFate string

const (
	// fateRevoked: the API ended the token, so a copy of it no longer works.
	fateRevoked tokenFate = "revoked"
	// fateAlreadyEnded: it was dead before the logout, past its end or refused
	// by the API.
	fateAlreadyEnded tokenFate = "already_ended"
	// fateStillValid: the API could not be asked or did not end it, and anyone
	// who copied the token can use it until it expires.
	fateStillValid tokenFate = "still_valid"
	// fateNotAsked is only for -everywhere: the stored token is no longer
	// accepted, so the API could not be asked to end the user's other tokens, and
	// they stay valid. A dead token is a finished logout of itself, but not of
	// the others, which is what was asked for.
	fateNotAsked tokenFate = "not_asked"
)

// loggedOut is one session a logout forgot, and what became of its token.
type loggedOut struct {
	API   string    `json:"api"`
	Token tokenFate `json:"token"`
	// Reason says why a token is still valid.
	Reason string `json:"reason,omitempty"`
	// ExpiresAt is when the token ends by itself, as the token states it.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Everywhere is whether the API was asked to end every token of the user
	// and not only this one.
	Everywhere bool `json:"everywhere,omitempty"`
}

type logoutResult struct {
	Removed  []string    `json:"removed"`
	Sessions []loggedOut `json:"sessions"`
}

const logoutDescription = `Ask the API to end the stored token of the API in use, or with -all of every
API, then forget it here. A token that the API ended no longer works for anyone
who copied it.

-everywhere asks the API to end every token of the signed-in user, on every
machine and for every sign-in, and not only this one: use it when a token may
have leaked and no one can tell which copy. It needs a token the API still
accepts, since the API has to know who is asking; with a dead one it ends nothing
and says so. A sign-in made within a second of it is ended too: wait a second,
then sign in again.

The session is forgotten even when the API cannot be reached or does not end
the token: the command then says so, with how long the token stays valid, and
exits 1. -all also works on a sessions file that cannot be read, by removing
it; the tokens in a file that cannot be read are not asked to end.
`

func (a *app) authLogout(ctx context.Context, args []string) error {
	var all, everywhere bool
	fs := a.flags("auth logout", "gembo auth logout [-all] [-everywhere]", logoutDescription)
	fs.BoolVar(&all, "all", false, "end and forget the sessions of every API, not only the one in use")
	fs.BoolVar(&everywhere, "everywhere", false, "end every token of the signed-in user at the API, not only the stored one")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usagef("auth logout takes no arguments, got %q", rest[0])
	}
	base, err := parseAPIURL(a.apiURL)
	if err != nil {
		return err
	}
	store, err := a.mustStore()
	if err != nil {
		return err
	}

	// Which sessions are to go is decided first, and each token is asked to end
	// before its copy here is forgotten: once forgotten it could not be asked
	// again.
	var keys []string
	unreadable := false
	file, loadErr := store.load()
	switch {
	case loadErr == nil && all:
		for key := range file.Sessions {
			keys = append(keys, key)
		}
		slices.Sort(keys)
	case loadErr == nil:
		if _, ok := file.Sessions[sessionKey(base)]; ok {
			keys = []string{sessionKey(base)}
		}
	case all:
		// Getting out must not depend on the file being whole.
		unreadable = true
	default:
		return loadErr
	}

	var outcomes []loggedOut
	for _, key := range keys {
		outcomes = append(outcomes, a.endToken(ctx, key, file.Sessions[key], everywhere))
	}

	if all {
		if err := store.remove(); err != nil {
			return err
		}
	} else if len(keys) > 0 {
		// The file is read again, so that a sign-in to another API made while the
		// API was being asked is not lost.
		file, err := store.load()
		if err != nil {
			return err
		}
		delete(file.Sessions, keys[0])
		if err := store.save(file); err != nil {
			return err
		}
	}

	failed := false
	for _, o := range outcomes {
		failed = failed || o.Token == fateStillValid || o.Token == fateNotAsked
	}

	if a.asJSON {
		res := logoutResult{Removed: keys, Sessions: outcomes}
		if res.Removed == nil {
			res.Removed, res.Sessions = []string{}, []loggedOut{}
		}
		if err := a.emit(res); err != nil {
			return err
		}
	} else {
		a.renderLogout(outcomes, all, base, unreadable)
	}
	if strings.TrimSpace(a.p.Getenv(envToken)) != "" {
		a.eprintf("note: %s is set in this environment and still signs this shell in\n", envToken)
	}
	if failed {
		return errReported
	}
	return nil
}

// endToken asks the API a session belongs to to end its token, or with
// everywhere every token of its user. A token that is already dead needs no
// asking, unless everywhere was asked: a dead token cannot say who is asking, so
// the user's other tokens are not ended, and that is not a finished logout.
// Anything else, an API that cannot be reached or one that will not, leaves the
// token valid.
func (a *app) endToken(ctx context.Context, key string, s session, everywhere bool) loggedOut {
	out := loggedOut{API: key, ExpiresAt: s.ExpiresAt, Everywhere: everywhere}
	path := "/v1/auth/logout"
	if everywhere {
		path = "/v1/auth/logout-all"
	}
	if s.Token == "" || s.expired(a.now()) {
		out.Token = fateAlreadyEnded
		if everywhere {
			out.Token = fateNotAsked
			out.Reason = "the stored token has expired, so the API cannot be asked who to end the tokens of"
		}
		return out
	}
	out.Token = fateStillValid
	base, err := parseAPIURL(key)
	if err != nil {
		out.Reason = "the stored address is not one to send a token to: " + clean(err.Error())
		return out
	}
	c := newClient(base, a.timeout)
	c.token = s.Token
	_, err = c.call(ctx, http.MethodPost, path, nil, nil)
	var ae *APIError
	switch {
	case err == nil:
		out.Token = fateRevoked
	case errors.As(err, &ae) && ae.Status == http.StatusUnauthorized && everywhere:
		// The stored token is dead, but only the API's word on it is: it does not
		// know who is asking, so nothing else was ended.
		out.Token = fateNotAsked
		out.Reason = "the API no longer accepts the stored token, so it cannot be asked who to end the tokens of: " + clean(ae.Message)
	case errors.As(err, &ae) && ae.Status == http.StatusUnauthorized:
		// Past its end, ended already, or signed with a key the API no longer has:
		// whichever it is, the API does not accept it.
		out.Token = fateAlreadyEnded
	case errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusMethodNotAllowed):
		if everywhere {
			out.Reason = "this API has no logout-everywhere route, so it is older than this gembo and cannot end a user's tokens"
		} else {
			out.Reason = "this API has no logout route, so it is older than this gembo and cannot end a token"
		}
	default:
		out.Reason = clean(err.Error())
	}
	return out
}

func (a *app) renderLogout(outcomes []loggedOut, all bool, base *url.URL, unreadable bool) {
	now := a.now()
	switch {
	case len(outcomes) == 0 && unreadable:
		a.println("Removed the sessions file, which could not be read.")
	case len(outcomes) == 0 && all:
		a.println("No stored session: nothing was removed.")
	case len(outcomes) == 0:
		a.printf("Not signed in to %s: nothing to remove.\n", sessionKey(base))
	}
	for _, o := range outcomes {
		switch o.Token {
		case fateRevoked:
			if o.Everywhere {
				a.printf("Signed out of %s. The API ended every token of this user, on every machine.\n", clean(o.API))
				a.println("A sign-in made within a second of this is ended too: wait a second, then sign in again.")
				continue
			}
			a.printf("Signed out of %s. The API ended the token.\n", clean(o.API))
		case fateAlreadyEnded:
			a.printf("Signed out of %s. The token had already ended.\n", clean(o.API))
		case fateNotAsked:
			a.printf("Signed out of %s.\n", clean(o.API))
			a.eprintf("warning: the other tokens of this user at %s were NOT ended: %s.\n  They stay valid until they expire. Sign in, then run this again.\n", clean(o.API), o.Reason)
		default:
			a.printf("Signed out of %s.\n", clean(o.API))
			if o.Everywhere {
				a.eprintf("warning: the tokens of this user at %s were NOT ended: %s.\n  Anyone who copied one can use it until it expires (the one stored here: %s).\n", clean(o.API), o.Reason, endOf(o.ExpiresAt, now))
				continue
			}
			a.eprintf("warning: the token for %s was NOT ended: %s.\n  Anyone who copied it can use it %s.\n", clean(o.API), o.Reason, validUntil(o.ExpiresAt, now))
		}
	}
	if unreadable && len(outcomes) > 0 {
		a.eprintln("note: the sessions file could not be read, so its tokens were not asked to end")
	}
}

// validUntil says how long a token that was not ended can still be used.
func validUntil(expiresAt, now time.Time) string {
	if expiresAt.IsZero() {
		return "until the API stops accepting it: the token states no end"
	}
	return "until it expires (" + endOf(expiresAt, now) + ")"
}

// endOf says when a token ends by itself, as the token states it.
func endOf(expiresAt, now time.Time) string {
	if expiresAt.IsZero() {
		return "it states no end"
	}
	return fmt.Sprintf("%s, %s", ts(expiresAt), relTime(expiresAt, now))
}
