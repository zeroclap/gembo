package execlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Read returns every record kept in dir, oldest file first, in the order they
// were written. A line that is not a record of a version this package knows is
// an error: a reader that skipped one could not say it rebuilt a run.
func Read(dir string) ([]Record, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read execution log: %w", err)
	}
	var names []string
	for _, e := range entries {
		if _, ok := dayOf(e.Name()); ok {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	var out []Record
	for _, name := range names {
		records, err := readFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		out = append(out, records...)
	}
	return out, nil
}

func readFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read execution log: %w", err)
	}
	defer func() { _ = f.Close() }()
	var out []Record
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for n := 1; lines.Scan(); n++ {
		var r Record
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		// Every version so far only added to the one before.
		if r.V < 1 || r.V > SchemaVersion {
			return nil, fmt.Errorf("%s line %d: schema version %d, this reads up to %d", path, n, r.V, SchemaVersion)
		}
		out = append(out, r)
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return out, nil
}
