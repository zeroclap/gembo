package gembocli

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Which API a run goes to decides where its orders go, so it is settled here and
// nowhere else.

// chosenBy is how the API of a run was chosen.
type chosenBy string

const (
	byFlag    chosenBy = "flag"    // -api
	byCurrent chosenBy = "current" // the current API, set by "gembo api use"
)

// apiTarget is the API a run goes to.
type apiTarget struct {
	base *url.URL
	// name is the name it was chosen by, "" when it was given as an address.
	name string
	by   chosenBy
}

// address is the API's address, which its session is kept under.
func (t *apiTarget) address() string { return sessionKey(t.base) }

// String is how the operator is told which API it is.
func (t *apiTarget) String() string { return describeAPI(t.name, t.address()) }

// ref is what -api takes to reach it again.
func (t *apiTarget) ref() string {
	if t.name != "" {
		return t.name
	}
	return clean(t.address())
}

// describeAPI is an API's name and address, or the address of one with no name.
func describeAPI(name, address string) string {
	if name == "" {
		return clean(address)
	}
	return fmt.Sprintf("%s (%s)", clean(name), clean(address))
}

// chooseAPI finds the API this run goes to: the one -api names, by name or
// address, and without -api the current one. With neither, nothing is sent: no
// address is assumed.
//
// An API that came from the stored setting is said on stderr before anything is
// done with it, so that no command goes somewhere the operator cannot see. It is
// decided, and said, once a run.
func (a *app) chooseAPI() (*apiTarget, error) {
	if a.target != nil {
		return a.target, nil
	}
	var t *apiTarget
	var err error
	// A -api that is empty, from an unset variable say, is a wrong address and
	// not a request for the current API.
	switch {
	case a.apiFlagSet:
		t, err = a.givenAPI(a.apiFlag)
	case a.admin:
		t, err = a.currentAdminAPI()
	default:
		t, err = a.currentAPI()
	}
	if err != nil {
		return nil, err
	}
	a.target = t
	return t, nil
}

// givenAPI is the API -api named: an address, or the name of a stored one. The
// config file is read only for a name, so that an address works whatever state
// the file is in.
func (a *app) givenAPI(value string) (*apiTarget, error) {
	value = strings.TrimSpace(value)
	if !apiNamePattern.MatchString(value) {
		base, err := parseAPIURL(value)
		if err != nil {
			return nil, err
		}
		return &apiTarget{base: base, by: byFlag}, nil
	}
	file, err := a.config()
	if err != nil {
		return nil, fmt.Errorf("look up the API %q of -api: %w", value, err)
	}
	entry, ok := file.APIs[value]
	if !ok {
		return nil, fmt.Errorf("-api: no API is named %q (%s): name it with \"gembo api add %s URL\", or give an address like https://host", value, file.knownNames(), value)
	}
	return storedAPI(value, entry, byFlag)
}

// storedAPI is a named API. Its address is checked again here, since the file
// may have been edited since it was added.
func storedAPI(name string, entry namedAPI, by chosenBy) (*apiTarget, error) {
	base, err := parseAPIURL(entry.URL)
	if err != nil {
		return nil, fmt.Errorf("the API %s in the config file: %w", clean(name), err)
	}
	return &apiTarget{base: base, name: name, by: by}, nil
}

// currentAPI is the stored current API.
func (a *app) currentAPI() (*apiTarget, error) {
	file, err := a.config()
	if err != nil {
		return nil, fmt.Errorf("find the current API: %w\nor name the API with -api", err)
	}
	if file.Current == "" {
		return nil, noCurrentAPI(file)
	}
	t, err := storedAPI(file.Current, file.APIs[file.Current], byCurrent)
	if err != nil {
		return nil, err
	}
	a.eprintf("gembo: using the current API %s\n", t)
	return t, nil
}

// currentAdminAPI is the stored current admin API. There is no falling back to
// the current API: that one serves users, and is not where staff's commands go.
func (a *app) currentAdminAPI() (*apiTarget, error) {
	file, err := a.config()
	if err != nil {
		return nil, fmt.Errorf("find the current admin API: %w\nor name the admin API with -api", err)
	}
	if file.CurrentAdmin == "" {
		return nil, fmt.Errorf(`no current admin API: name it with "gembo api add NAME URL" and "gembo api use -admin NAME", or give -api (%s)`, file.knownNames())
	}
	t, err := storedAPI(file.CurrentAdmin, file.APIs[file.CurrentAdmin], byCurrent)
	if err != nil {
		return nil, err
	}
	a.eprintf("gembo: using the current admin API %s\n", t)
	return t, nil
}

// noCurrentAPI is the error of having no API to go to.
func noCurrentAPI(file *configFile) error {
	if len(file.APIs) == 0 {
		return errors.New(`no API: name one with "gembo api add NAME URL" and "gembo api use NAME", or give -api`)
	}
	return fmt.Errorf(`no current API: set one with "gembo api use NAME" (%s), or give -api`, file.knownNames())
}

// command is a gembo command line that goes to the same API as this run, for a
// hint that the operator may paste. -api is repeated when it chose the API:
// without it the line would go to the current API, which may be another one.
func (a *app) command(rest string) string {
	if a.target != nil && a.target.by == byFlag {
		return "gembo -api " + a.target.ref() + " " + rest
	}
	// halt, resume and guard totals go to the admin API by themselves; anything
	// else has to be told to.
	if a.admin && rest != "resume" && rest != "guard totals" && !strings.HasPrefix(rest, "halt") {
		return "gembo -admin " + rest
	}
	return "gembo " + rest
}
