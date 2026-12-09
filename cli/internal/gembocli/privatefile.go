package gembocli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// envConfigDir moves gembo's config directory, where both of its files are.
const envConfigDir = "GEMBO_CONFIG_DIR"

// maxPrivateFileBytes bounds what is read, so that a wrong file at that path
// cannot fill memory.
const maxPrivateFileBytes = 1 << 20

// privateFile is one of the files gembo keeps in its config directory: the
// sessions, which hold tokens, and the config, which decides where a command
// goes. Only its owner may read it: it is created with mode 0600 in a 0700
// directory, written by renaming a finished temporary file over it, so a crash
// leaves the old one whole, and refused when other users can read it, as ssh
// does with a key.
type privateFile struct {
	dir  string
	name string // like "sessions.json"
	// what is how an error calls it, like "sessions file".
	what string
	// ifRead is what to do, besides the chmod, when other users could read it.
	ifRead string
}

func (p privateFile) path() string { return filepath.Join(p.dir, p.name) }

// read returns the whole file. A file that is not there is fs.ErrNotExist.
func (p privateFile) read() ([]byte, error) {
	f, err := os.Open(p.path())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", p.what, err)
	}
	defer func() { _ = f.Close() }()

	// The mode is read from the open file, not from its path, so that it cannot
	// be swapped between the check and the read.
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s %s: %w", p.what, p.path(), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %s is not a regular file", p.what, p.path())
	}
	// Windows has no group or other bits to read.
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return nil, fmt.Errorf("%s %s can be read by other users (mode %04o): run chmod 600 %s, and %s", p.what, p.path(), perm, p.path(), p.ifRead)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPrivateFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", p.what, p.path(), err)
	}
	if len(raw) > maxPrivateFileBytes {
		return nil, fmt.Errorf("%s %s is larger than %d bytes: it is not a %s", p.what, p.path(), maxPrivateFileBytes, p.what)
	}
	return raw, nil
}

// write replaces the file with raw and a line ending.
func (p privateFile) write(raw []byte) error {
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return fmt.Errorf("create directory of the %s: %w", p.what, err)
	}
	// CreateTemp makes the file 0600, and it is renamed over the real one only
	// once it is whole and on disk.
	tmp, err := os.CreateTemp(p.dir, strings.TrimSuffix(p.name, ".json")+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create %s: %w", p.what, err)
	}
	tmpName := tmp.Name()
	cleanup := func(cause error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return cause
	}
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return cleanup(fmt.Errorf("protect %s: %w", p.what, err))
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		return cleanup(fmt.Errorf("write %s: %w", p.what, err))
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(fmt.Errorf("write %s: %w", p.what, err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("write %s: %w", p.what, err)
	}
	if err := os.Rename(tmpName, p.path()); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace %s: %w", p.what, err)
	}
	return nil
}

// remove deletes the file. A file that is not there is already removed.
func (p privateFile) remove() error {
	if err := os.Remove(p.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", p.what, err)
	}
	return nil
}
