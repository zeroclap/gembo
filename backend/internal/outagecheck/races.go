package outagecheck

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// guardedFrames mark a race this repository must not have (issue #42): CCXT's
// market loading and its reconnect backoff, which crashed the collector.
var guardedFrames = []string{"LoadMarkets", "SetMarkets", "CalculateWsBackoffDelay"}

const modulePrefix = "github.com/zeroclap/gembo/"

// GoraceLogPath returns the log_path set in a GORACE value.
func GoraceLogPath(gorace string) string {
	for _, field := range strings.Fields(gorace) {
		if path, ok := strings.CutPrefix(field, "log_path="); ok {
			return path
		}
	}
	return ""
}

// ReadRaceLog returns the reports the race detector wrote for this process. It
// writes none to a file that was never created.
func ReadRaceLog(logPath string, pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("%s.%d", logPath, pid))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return splitRaces(string(data)), nil
}

func splitRaces(log string) []string {
	var out []string
	for _, block := range strings.Split(log, "==================") {
		if strings.Contains(block, "WARNING: DATA RACE") {
			out = append(out, block)
		}
	}
	return out
}

// accessStacks returns the function names of the stacks of the two racing
// accesses. The stacks that say where the goroutines were started are left out.
func accessStacks(report string) [][]string {
	var stacks [][]string
	inAccess := false
	for _, line := range strings.Split(report, "\n") {
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(line, " by ") && (strings.HasPrefix(lower, "read at ") || strings.HasPrefix(lower, "write at ") ||
			strings.HasPrefix(lower, "previous ") || strings.HasPrefix(lower, "atomic ")):
			stacks = append(stacks, nil)
			inAccess = true
		case strings.HasPrefix(line, "Goroutine "):
			inAccess = false
		case inAccess && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   "):
			frame := strings.TrimSpace(line)
			if i := strings.LastIndex(frame, "("); i > 0 && strings.HasSuffix(frame, ")") {
				frame = frame[:i]
			}
			stacks[len(stacks)-1] = append(stacks[len(stacks)-1], frame)
		}
	}
	return stacks
}

// topFrame is the first frame of a stack outside the Go runtime and library.
func topFrame(stack []string) string {
	for _, frame := range stack {
		if strings.Contains(frame, "github.com/") {
			return frame
		}
	}
	if len(stack) > 0 {
		return stack[0]
	}
	return "?"
}

func guarded(stacks [][]string) bool {
	for _, stack := range stacks {
		if strings.HasPrefix(topFrame(stack), modulePrefix) {
			return true
		}
		for _, frame := range stack {
			for _, name := range guardedFrames {
				if strings.Contains(frame, name) {
					return true
				}
			}
		}
	}
	return false
}

// RaceSummary counts the reports of a run.
type RaceSummary struct {
	Total, Guarded int
	pairs          map[string]int // "access <-> access", with GUARDED in front of those
}

// SummarizeRaces counts reports, and how many of them are guarded.
func SummarizeRaces(reports []string) RaceSummary {
	s := RaceSummary{Total: len(reports), pairs: make(map[string]int)}
	short := strings.NewReplacer("github.com/ccxt/ccxt/go/v4/pro.", "pro.", "github.com/ccxt/ccxt/go/v4.", "", modulePrefix, "")
	for _, report := range reports {
		stacks := accessStacks(report)
		var tops []string
		for _, stack := range stacks {
			tops = append(tops, short.Replace(topFrame(stack)))
		}
		slices.Sort(tops)
		pair := strings.Join(tops, " <-> ")
		if guarded(stacks) {
			s.Guarded++
			pair = "GUARDED " + pair
		}
		s.pairs[pair]++
	}
	return s
}

func (s RaceSummary) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "races: %d reports, %d guarded\n", s.Total, s.Guarded)
	pairs := make([]string, 0, len(s.pairs))
	for pair := range s.pairs {
		pairs = append(pairs, pair)
	}
	slices.Sort(pairs)
	for _, pair := range pairs {
		fmt.Fprintf(&b, "  %3dx %s\n", s.pairs[pair], pair)
	}
	return b.String()
}
