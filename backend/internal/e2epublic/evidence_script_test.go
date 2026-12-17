package e2epublic

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// checkScript is what e2e-live.yml runs on the logs it reads back. It lives
// outside the Go module, three directories above this package.
var checkScript = filepath.Join("..", "..", "..", ".github", "scripts", "check-e2e-evidence.sh")

// runCheck writes log to a file and runs the script on it, returning whether it
// accepted the log and what it said.
func runCheck(t *testing.T, log string) (bool, string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	if _, err := os.Stat(checkScript); err != nil {
		t.Fatalf("the evidence check script is missing: %v", err)
	}
	file := filepath.Join(t.TempDir(), "evidence.txt")
	if err := os.WriteFile(file, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := exec.Command(bash, checkScript, file)
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatalf("running the script: %v", err)
		}
	}
	return err == nil, out.String()
}

// cloudLogging is what Cloud Logging hands back for a block: it keeps no blank
// lines. The two progress lines before the block are what the job writes to
// stderr first.
func cloudLogging(block string) []string {
	lines := []string{
		"starting redis, market-data-collector (live) and api for okx",
		"stack is up after 1.8s; observing okx for 1m0s",
	}
	for _, l := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestEvidenceBlockIsClosedWithItsLength(t *testing.T) {
	spec := testSpec()
	rep := Evaluate(spec, goodData(spec))
	rep.Mode, rep.Commit = "replay", "abc1234"
	var buf bytes.Buffer
	rep.WriteSummary(&buf)
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")

	last := lines[len(lines)-1]
	var n int
	if _, err := fmt.Sscanf(last, EvidenceEndFormat, &n); err != nil {
		t.Fatalf("the last line is %q, want the closing line: %v", last, err)
	}
	if lines[0] != EvidenceHeader {
		t.Errorf("first line = %q, want %q", lines[0], EvidenceHeader)
	}
	nonBlank := 0
	for _, l := range lines[:len(lines)-1] {
		if strings.TrimSpace(l) != "" {
			nonBlank++
		}
	}
	if n != nonBlank {
		t.Errorf("closing line says %d lines, the block has %d non-blank ones", n, nonBlank)
	}
}

// TestEvidenceCheckScript pins the contract between WriteSummary and the script
// the live job runs: a whole block passes whatever lines surround it, and a
// block that has lost any single line (the header, a line in the middle, the
// verdict, the closing line itself) does not.
func TestEvidenceCheckScript(t *testing.T) {
	spec := testSpec()

	pass := Evaluate(spec, goodData(spec))
	pass.Mode, pass.Commit = "live", "abc1234"

	failData := goodData(spec)
	failData.Markets[btc] = nil
	fail := Evaluate(spec, failData)
	fail.Mode = "live"
	// A log tail has blank lines, indented lines and JSON lines of its own.
	fail.LogTail = "--- collector (last 4 lines) ---\nfirst\n\n   indented\n{\"level\":\"INFO\",\"msg\":\"started\"}\nlast\n\n--- api (last 1 lines) ---\nlisten\n"

	for name, rep := range map[string]Report{"passing run": pass, "failing run": fail} {
		var buf bytes.Buffer
		rep.WriteSummary(&buf)
		whole := cloudLogging(buf.String())

		t.Run(name+" whole", func(t *testing.T) {
			if ok, out := runCheck(t, strings.Join(whole, "\n")+"\n"); !ok {
				t.Fatalf("a whole block was rejected: %s", out)
			}
			// Lines that follow the block (Cloud Run's own) change nothing.
			if ok, out := runCheck(t, strings.Join(append(whole, "Container called exit(0)."), "\n")+"\n"); !ok {
				t.Fatalf("a whole block followed by another line was rejected: %s", out)
			}
		})

		// Drop each line of the block in turn, the preamble excepted.
		for i := 2; i < len(whole); i++ {
			dropped := whole[i]
			t.Run(fmt.Sprintf("%s lacking line %d", name, i-1), func(t *testing.T) {
				partial := append(append([]string{}, whole[:i]...), whole[i+1:]...)
				ok, out := runCheck(t, strings.Join(partial, "\n")+"\n")
				if ok {
					t.Fatalf("a block lacking %q was accepted", dropped)
				}
				if strings.TrimSpace(out) == "" {
					t.Error("the script must say why it rejected the log")
				}
			})
		}
	}

	t.Run("no block at all", func(t *testing.T) {
		ok, out := runCheck(t, "starting redis, market-data-collector (live) and api for okx\n")
		if ok || !strings.Contains(out, "no evidence block") {
			t.Fatalf("ok=%v out=%q", ok, out)
		}
	})
	t.Run("empty log", func(t *testing.T) {
		if ok, _ := runCheck(t, ""); ok {
			t.Fatal("an empty log was accepted")
		}
	})
	t.Run("reasons", func(t *testing.T) {
		var buf bytes.Buffer
		pass.WriteSummary(&buf)
		whole := cloudLogging(buf.String())
		cases := map[string][]string{
			"the evidence header line is missing":               whole[3:],
			"the closing line of the evidence block is missing": whole[:len(whole)-1],
			fmt.Sprintf("of %d lines", len(whole)-3):            append(append([]string{}, whole[:5]...), whole[6:]...),
		}
		for want, lines := range cases {
			ok, out := runCheck(t, strings.Join(lines, "\n")+"\n")
			if ok || !strings.Contains(out, want) {
				t.Errorf("want rejection mentioning %q, got ok=%v out=%q", want, ok, out)
			}
		}
	})
}

// Cloud Logging turns a line that is a JSON object into a structured payload,
// which the live job's text read does not return: the process logs are JSON, so
// a failing run's block came back short of exactly those lines.
func TestEvidenceBlockHasNoBareJSONLine(t *testing.T) {
	failData := goodData(testSpec())
	failData.Markets[btc] = nil
	rep := Evaluate(testSpec(), failData) // the tail is printed for a failure only
	rep.LogTail = "--- collector (last 2 lines) ---\n{\"msg\":\"one\"}\n  {\"msg\":\"indented\"}\n"
	var buf bytes.Buffer
	rep.WriteSummary(&buf)

	found := 0
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			t.Errorf("line would be read as a structured payload: %q", line)
		}
		if strings.Contains(line, `"msg"`) {
			found++
		}
	}
	if found != 2 {
		t.Errorf("the block holds %d of the 2 log lines", found)
	}
}

// A run of several venues prints the same block, so that what reads one reads
// the other (issue #238): the same header and closing line, the closing line's
// count right, a whole block accepted and one that lost a line not, and no log
// line that Cloud Logging would take for a structured payload.
func TestOpportunityEvidenceBlockIsReadByTheSameScript(t *testing.T) {
	spec := testOpportunitySpec()
	pass := EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec), Polls: 7})
	pass.Mode, pass.Commit = ModeReplay, "abc1234"

	missing := servedBy(spec)[1:]
	fail := EvaluateOpportunities(spec, OpportunityData{Rows: missing})
	fail.Mode = ModeLive
	fail.LogTail = "--- arbitrage-worker (last 2 lines) ---\n{\"level\":\"INFO\",\"msg\":\"started\"}\n\n   indented\n"

	for name, rep := range map[string]OpportunityReport{"passing run": pass, "failing run": fail} {
		var buf bytes.Buffer
		rep.WriteSummary(&buf)
		lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")

		if lines[0] != EvidenceHeader {
			t.Errorf("%s: first line = %q, want %q", name, lines[0], EvidenceHeader)
		}
		var n int
		if _, err := fmt.Sscanf(lines[len(lines)-1], EvidenceEndFormat, &n); err != nil {
			t.Fatalf("%s: the last line is %q: %v", name, lines[len(lines)-1], err)
		}
		nonBlank := 0
		for _, l := range lines[:len(lines)-1] {
			if strings.TrimSpace(l) != "" {
				nonBlank++
			}
			if strings.HasPrefix(strings.TrimSpace(l), "{") {
				t.Errorf("%s: %q would be read as a structured payload", name, l)
			}
		}
		if n != nonBlank {
			t.Errorf("%s: closing line says %d lines, the block has %d non-blank ones", name, n, nonBlank)
		}

		whole := cloudLogging(buf.String())
		if ok, out := runCheck(t, strings.Join(whole, "\n")+"\n"); !ok {
			t.Fatalf("%s: a whole block was rejected: %s", name, out)
		}
		partial := append(append([]string{}, whole[:5]...), whole[6:]...)
		if ok, _ := runCheck(t, strings.Join(partial, "\n")+"\n"); ok {
			t.Errorf("%s: a block lacking a line was accepted", name)
		}
	}

	var out bytes.Buffer
	fail.WriteSummary(&out)
	for _, want := range []string{"opportunity_missing", "pairs=2/3", "needs non-US egress", "process logs:", "  | "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("a failing summary lacks %q:\n%s", want, out.String())
		}
	}
}
