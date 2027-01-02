package gembocli

import (
	"bytes"
	"errors"
	"fmt"
	"time"
)

// "gembo api" names APIs and keeps one of them current (issue #113), the way
// "gcloud config" keeps a project. These commands only read and write files on
// this machine: none of them asks anything of an API. target.go says which API a
// run then goes to.

const apiUsage = `Usage:
  gembo api add NAME URL           name an API
  gembo api use [-admin] NAME      make it the current API, for runs that name none
  gembo api list                   the named APIs, the current ones marked, and who is signed in to each
  gembo api current [-admin]       the current API
  gembo api remove NAME            forget a name; the session stored for its address stays

-admin is the current admin API, which staff's commands go to: halt and resume.
`

func (a *app) apiCommand(args []string) error {
	if len(args) == 0 {
		return usagef("api needs a subcommand\n\n%s", apiUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		return a.apiAdd(rest)
	case "use":
		return a.apiUse(rest)
	case "list":
		return a.apiList(rest)
	case "current":
		return a.apiCurrent(rest)
	case "remove":
		return a.apiRemove(rest)
	}
	return usagef("unknown api subcommand %q\n\n%s", sub, apiUsage)
}

// apiRef is a named API as -json prints it.
type apiRef struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// mustConfigStore is the config store for a command that cannot work without one.
func (a *app) mustConfigStore() (*configStore, error) {
	dir, err := a.configDir()
	if err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, fmt.Errorf("no place to keep the APIs: set %s to an absolute directory", envConfigDir)
	}
	return &configStore{dir: dir}, nil
}

// config is the config file, an empty one when there is nowhere to keep one.
func (a *app) config() (*configFile, error) {
	dir, err := a.configDir()
	if err != nil {
		return nil, err
	}
	if dir == "" {
		return newConfigFile(), nil
	}
	return (&configStore{dir: dir}).load()
}

// oneName reads the NAME argument of use and remove.
func oneName(command string, rest []string) (string, error) {
	if len(rest) != 1 {
		return "", usagef("%s takes one API name", command)
	}
	return rest[0], nil
}

func unknownName(name string, file *configFile) error {
	return fmt.Errorf("no API is named %q (%s)", name, file.knownNames())
}

func (a *app) apiAdd(args []string) error {
	fs := a.flags("api add", "gembo api add NAME URL", "Give an API a name, to use it as -api NAME or to make it current with api use.\nIt asks nothing of the API. Plain http is accepted only for this machine.\nA name that is taken keeps its address: remove it first to point it elsewhere.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return usagef("api add takes a name and an address")
	}
	name := rest[0]
	if !apiNamePattern.MatchString(name) {
		return usagef("%q is not a name: %s", name, apiNameRule)
	}
	base, err := parseAPIURL(rest[1])
	if err != nil {
		return err
	}
	if base.User != nil {
		return errors.New("an API address holds no user or password: sign in with \"gembo auth login\"")
	}
	address := sessionKey(base)

	store, err := a.mustConfigStore()
	if err != nil {
		return err
	}
	file, err := store.load()
	if err != nil {
		return err
	}
	// Pointing a name elsewhere changes where "-api NAME", and if it is current
	// every bare command, goes. That takes two commands, not a repeated one.
	if old, ok := file.APIs[name]; ok && old.URL != address {
		return fmt.Errorf("%s is already %s: to point it elsewhere, run \"gembo api remove %s\" first", name, clean(old.URL), name)
	}
	file.APIs[name] = namedAPI{URL: address}
	if err := store.save(file); err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(apiRef{Name: name, Address: address})
	}
	a.printf("Added API %s.\n", describeAPI(name, address))
	if file.Current != name {
		a.printf("Make it the current one with: gembo api use %s\n", name)
	}
	return nil
}

func (a *app) apiUse(args []string) error {
	admin := a.admin
	fs := a.flags("api use", "gembo api use [-admin] NAME", "Make a named API the current one: every command that has no -api then goes to\nit, orders included, and says so on stderr. With -admin it is the current admin\nAPI instead, which halt, resume and \"gembo -admin auth ...\" go to.\n")
	fs.BoolVar(&admin, "admin", admin, "the current admin API, for staff")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	name, err := oneName("api use", rest)
	if err != nil {
		return err
	}
	store, err := a.mustConfigStore()
	if err != nil {
		return err
	}
	file, err := store.load()
	if err != nil {
		return err
	}
	entry, ok := file.APIs[name]
	if !ok {
		return unknownName(name, file)
	}
	t, err := storedAPI(name, entry, byCurrent)
	if err != nil {
		return err
	}
	what, login := "API", "gembo auth login"
	if admin {
		file.CurrentAdmin = name
		what, login = "admin API", "gembo -admin auth login"
	} else {
		file.Current = name
	}
	if err := store.save(file); err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(apiRef{Name: name, Address: t.address()})
	}
	a.printf("The current %s is now %s.\n", what, t)
	// Only what is stored here is read: a sessions file that cannot be read is
	// for the command that needs it to report.
	if sessions, err := a.sessions(); err == nil {
		if s, ok := sessions[t.address()]; !ok || s.expired(a.now()) {
			a.printf("Not signed in to it: run %s\n", login)
		}
	}
	return nil
}

// sessions are the stored sessions, by address. None when there is nowhere to
// keep them.
func (a *app) sessions() (map[string]session, error) {
	store, err := a.store()
	if err != nil || store == nil {
		return nil, err
	}
	file, err := store.load()
	if err != nil {
		return nil, err
	}
	return file.Sessions, nil
}

// listedAPI is one line of "api list": a named API and the session stored for
// its address.
type listedAPI struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Current bool   `json:"current"`
	// CurrentAdmin is that staff's commands go to it.
	CurrentAdmin bool `json:"current_admin,omitempty"`
	// SignedIn is that a session is stored that has not ended. The API is not
	// asked: "auth status" does that.
	SignedIn  bool      `json:"signed_in"`
	Email     string    `json:"email,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func (a *app) apiList(args []string) error {
	fs := a.flags("api list", "gembo api list", "List the named APIs, mark the current one, and say who is signed in to each, as\nstored on this machine. No API is asked.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usagef("api list takes no arguments, got %q", rest[0])
	}
	file, err := a.config()
	if err != nil {
		return err
	}
	sessions, err := a.sessions()
	if err != nil {
		return err
	}
	now := a.now()
	listed := make([]listedAPI, 0, len(file.APIs))
	for _, name := range file.names() {
		entry := file.APIs[name]
		l := listedAPI{Name: name, Address: entry.URL, Current: name == file.Current, CurrentAdmin: name == file.CurrentAdmin}
		// The session is the one a run would find, so the address is read the way
		// a run reads it.
		if base, err := parseAPIURL(entry.URL); err == nil {
			if s, ok := sessions[sessionKey(base)]; ok {
				l.Email, l.ExpiresAt, l.SignedIn = s.Email, s.ExpiresAt, !s.expired(now)
			}
		}
		listed = append(listed, l)
	}
	if a.asJSON {
		return a.emit(listed)
	}
	if len(listed) == 0 {
		a.println("No API is named: add one with gembo api add NAME URL")
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("CURRENT\tNAME\tADDRESS\tSIGNED IN")
	for _, l := range listed {
		mark := ""
		switch {
		case l.Current && l.CurrentAdmin:
			mark = "*, admin"
		case l.Current:
			mark = "*"
		case l.CurrentAdmin:
			mark = "admin"
		}
		who := "no"
		switch {
		case l.SignedIn && l.ExpiresAt.IsZero():
			who = clean(l.Email) + ", no end stated"
		case l.SignedIn:
			who = clean(l.Email) + ", ends " + relTime(l.ExpiresAt, now)
		case l.Email != "":
			who = "no: the session of " + clean(l.Email) + " ended " + relTime(l.ExpiresAt, now)
		}
		tw.row("%s\t%s\t%s\t%s", mark, clean(l.Name), clean(l.Address), who)
	}
	tw.flush()
	a.write(out.Bytes())
	return nil
}

func (a *app) apiCurrent(args []string) error {
	admin := a.admin
	fs := a.flags("api current", "gembo api current [-admin]", "Print the current API, or with -admin the current admin API. Exits 1 when there\nis none.\n")
	fs.BoolVar(&admin, "admin", admin, "the current admin API, for staff")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usagef("api current takes no arguments, got %q", rest[0])
	}
	file, err := a.config()
	if err != nil {
		return err
	}
	current := file.Current
	if admin {
		current = file.CurrentAdmin
		if current == "" {
			return fmt.Errorf(`no current admin API: set one with "gembo api use -admin NAME" (%s)`, file.knownNames())
		}
	}
	if current == "" {
		return noCurrentAPI(file)
	}
	address := file.APIs[current].URL
	if a.asJSON {
		return a.emit(apiRef{Name: current, Address: address})
	}
	a.println(describeAPI(current, address))
	return nil
}

type removedAPI struct {
	Name            string `json:"name"`
	Address         string `json:"address"`
	WasCurrent      bool   `json:"was_current"`
	WasCurrentAdmin bool   `json:"was_current_admin,omitempty"`
}

func (a *app) apiRemove(args []string) error {
	fs := a.flags("api remove", "gembo api remove NAME", "Forget a name. Removing the current API leaves none. The session stored for its\naddress stays: auth logout ends it.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	name, err := oneName("api remove", rest)
	if err != nil {
		return err
	}
	store, err := a.mustConfigStore()
	if err != nil {
		return err
	}
	file, err := store.load()
	if err != nil {
		return err
	}
	entry, ok := file.APIs[name]
	if !ok {
		return unknownName(name, file)
	}
	res := removedAPI{Name: name, Address: entry.URL, WasCurrent: file.Current == name, WasCurrentAdmin: file.CurrentAdmin == name}
	delete(file.APIs, name)
	if res.WasCurrent {
		file.Current = ""
	}
	if res.WasCurrentAdmin {
		file.CurrentAdmin = ""
	}
	if err := store.save(file); err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(res)
	}
	a.printf("Removed API %s.\n", describeAPI(name, entry.URL))
	if res.WasCurrent {
		a.println(`It was the current API. There is none now: set one with "gembo api use NAME", or give -api.`)
	}
	if res.WasCurrentAdmin {
		a.println(`It was the current admin API. There is none now: set one with "gembo api use -admin NAME", or give -api.`)
	}
	if sessions, err := a.sessions(); err == nil {
		if _, ok := sessions[entry.URL]; ok {
			a.printf("The session for %s is still stored: end it with gembo -api %s auth logout\n", clean(entry.URL), clean(entry.URL))
		}
	}
	return nil
}
