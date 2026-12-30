package execlog

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultKeep is how long a day's file is kept.
const DefaultKeep = 365 * 24 * time.Hour

const (
	filePrefix = "executions-"
	fileSuffix = ".jsonl"
	dayLayout  = "2006-01-02"
)

// Log writes records: each to the process's log, and, with a directory, to a
// file of its day there. Writing never fails a caller: what cannot be stored is
// logged, and trading does not wait on it.
type Log struct {
	logger *slog.Logger
	dir    string
	keep   time.Duration
	now    func() time.Time

	mu     sync.Mutex
	file   *os.File
	day    string
	failed bool
}

// Option configures a Log.
type Option func(*Log)

// WithDir keeps the records in files in dir, for keep (DefaultKeep when 0).
func WithDir(dir string, keep time.Duration) Option {
	return func(l *Log) {
		l.dir = dir
		if keep > 0 {
			l.keep = keep
		}
	}
}

// WithClock sets the clock.
func WithClock(now func() time.Time) Option { return func(l *Log) { l.now = now } }

// New makes a log that writes to logger and, with WithDir, to files.
func New(logger *slog.Logger, opts ...Option) (*Log, error) {
	l := &Log{logger: logger, keep: DefaultKeep, now: time.Now}
	for _, o := range opts {
		o(l)
	}
	if l.dir != "" {
		if err := os.MkdirAll(l.dir, 0o750); err != nil {
			return nil, fmt.Errorf("execution log directory: %w", err)
		}
		if err := l.open(l.now().UTC().Format(dayLayout)); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// Write stores r, with the version and, if it has none, the time.
func (l *Log) Write(r Record) {
	if l == nil {
		return
	}
	r.V = SchemaVersion
	if r.At.IsZero() {
		r.At = l.now()
	}
	r.At = r.At.UTC()
	line, err := json.Marshal(r)
	if err != nil {
		l.logger.Error("execution log: record not written", "kind", r.Kind, "error", err)
		return
	}
	l.logger.Info("execution record", "record", json.RawMessage(line))
	if l.dir == "" {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	day := r.At.Format(dayLayout)
	if day != l.day || l.file == nil {
		if err := l.open(day); err != nil {
			l.fail(err)
			return
		}
	}
	if _, err := l.file.Write(append(line, '\n')); err != nil {
		l.fail(err)
		return
	}
	l.failed = false
}

// fail logs the first of a run of failures. The caller holds mu.
func (l *Log) fail(err error) {
	if !l.failed {
		l.logger.Error("execution log: records are not being kept", "dir", l.dir, "error", err)
	}
	l.failed = true
}

// open opens the file of day and removes those too old. The caller holds mu, or
// no one else has the log.
func (l *Log) open(day string) error {
	f, err := os.OpenFile(filepath.Join(l.dir, filePrefix+day+fileSuffix), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("open execution log: %w", err)
	}
	if l.file != nil {
		_ = l.file.Close()
	}
	l.file, l.day = f, day
	l.prune()
	return nil
}

// prune removes the files of days older than keep.
func (l *Log) prune() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		l.logger.Warn("execution log: old files not looked for", "error", err)
		return
	}
	oldest := l.now().UTC().Add(-l.keep).Format(dayLayout)
	for _, e := range entries {
		day, ok := dayOf(e.Name())
		if !ok || day >= oldest {
			continue
		}
		if err := os.Remove(filepath.Join(l.dir, e.Name())); err != nil {
			l.logger.Warn("execution log: old file not removed", "file", e.Name(), "error", err)
		}
	}
}

func dayOf(name string) (string, bool) {
	day, ok := strings.CutPrefix(name, filePrefix)
	if !ok {
		return "", false
	}
	day, ok = strings.CutSuffix(day, fileSuffix)
	if !ok {
		return "", false
	}
	_, err := time.Parse(dayLayout, day)
	return day, err == nil
}

// Close closes the file.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
