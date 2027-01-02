package gembocli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The config file holds the APIs the operator has named, and which of them is
// the current one (issue #113). It sits beside the sessions file. It holds no
// secret, but it decides where a command that names no API goes, an order
// included, so it is a privateFile too.
const (
	configFileName = "config.json"
	configVersion  = 1
)

// namedAPI is one API the operator named.
type namedAPI struct {
	// URL is the API's address, as sessionKey writes it.
	URL string `json:"url"`
}

type configFile struct {
	Version int `json:"version"`
	// Current is the name of the current API, "" when there is none.
	Current string `json:"current,omitempty"`
	// CurrentAdmin is the name of the current admin API, which staff's commands
	// go to (issue #398), "" when there is none.
	CurrentAdmin string              `json:"current_admin,omitempty"`
	APIs         map[string]namedAPI `json:"apis"`
}

func newConfigFile() *configFile {
	return &configFile{Version: configVersion, APIs: map[string]namedAPI{}}
}

// names lists the named APIs in order.
func (c *configFile) names() []string { return slices.Sorted(maps.Keys(c.APIs)) }

// apiNamePattern is what a name looks like. No ":" or "/" or ".", so that a name
// is never taken for an address, nor an address for a name.
var apiNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

const apiNameRule = "up to 32 lower case letters, digits, - and _, starting with a letter or a digit"

// configStore is the directory holding the config file.
type configStore struct{ dir string }

func (s *configStore) file() privateFile {
	return privateFile{dir: s.dir, name: configFileName, what: "config file",
		ifRead: "check its addresses if others may have changed them"}
}

func (s *configStore) path() string { return s.file().path() }

// load reads the file. A file that does not exist is an empty one. A file that
// is unreadable, too open, corrupt or from a newer gembo is an error, and
// nothing replaces it.
func (s *configStore) load() (*configFile, error) {
	raw, err := s.file().read()
	if errors.Is(err, fs.ErrNotExist) {
		return newConfigFile(), nil
	}
	if err != nil {
		return nil, err
	}
	var file configFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("config file %s is not valid JSON (%v): fix it, or remove it and add your APIs again", s.path(), err)
	}
	if file.Version != configVersion {
		return nil, fmt.Errorf("config file %s is version %d, this gembo reads version %d: use the gembo that wrote it, or remove the file", s.path(), file.Version, configVersion)
	}
	if file.APIs == nil {
		file.APIs = map[string]namedAPI{}
	}
	// A current API that is not there must not read as "none": that would send
	// the next command to the default instead.
	for what, name := range map[string]string{"current API": file.Current, "current admin API": file.CurrentAdmin} {
		if _, ok := file.APIs[name]; name != "" && !ok {
			return nil, fmt.Errorf("config file %s says the %s is %q, which it does not name: fix it, or remove it and add your APIs again", s.path(), what, clean(name))
		}
	}
	return &file, nil
}

// save writes the file. A file with no API left is removed instead.
func (s *configStore) save(file *configFile) error {
	if len(file.APIs) == 0 {
		return s.file().remove()
	}
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	return s.file().write(raw)
}

// knownNames is the end of an error about a name that is not there.
func (c *configFile) knownNames() string {
	if len(c.APIs) == 0 {
		return "none is named yet"
	}
	names := c.names()
	for i := range names {
		names[i] = clean(names[i])
	}
	return "named: " + strings.Join(names, ", ")
}
