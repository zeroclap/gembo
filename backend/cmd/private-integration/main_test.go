package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/ciaccounts"
)

// binDir holds one script per venue in place of its compiled tests.
func binDir(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for venue, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, venue+".test"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunPassesOnlyWhenEveryVenueDid(t *testing.T) {
	pass := func(v string) string { return "echo 'result " + v + " flat_at_end pass'" }
	for name, tc := range map[string]struct {
		binance string
		code    int
		want    string
	}{
		"every venue passes":   {pass("binance"), 0, "binance pass"},
		"a venue fails":        {pass("binance") + "; exit 1", 1, "binance fail"},
		"a venue ran no tests": {"echo 'testing: warning: no tests to run'", 1, "binance fail"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := binDir(t, map[string]string{"bybit": pass("bybit"), "binance": tc.binance, "okx": pass("okx"), "aster": pass("aster"), "hyperliquid": pass("hyperliquid"), "whitebit": pass("whitebit")})
			var out bytes.Buffer
			code := run(context.Background(), []string{"-bin-dir", dir}, nil, &out, &out)
			if code != tc.code {
				t.Errorf("exit %d, want %d:\n%s", code, tc.code, out.String())
			}
			// The venue after the one that failed still ran.
			for _, want := range []string{tc.want, "okx pass"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("no %q in:\n%s", want, out.String())
				}
			}
		})
	}
}

func TestRunSaysWhyATestCouldNotStart(t *testing.T) {
	var out bytes.Buffer
	code := run(context.Background(), []string{"-bin-dir", t.TempDir(), "-exchanges", "bybit"}, nil, &out, &out)
	if code != 1 || !strings.Contains(out.String(), "bybit.test: no such file") {
		t.Errorf("exit %d:\n%s", code, out.String())
	}
}

func TestRunRefusesABadCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{"-exchanges", "gate"},
		{"-expect-ip="},
		{"stray"},
	} {
		var out bytes.Buffer
		if code := run(context.Background(), args, nil, &out, &out); code != 2 {
			t.Errorf("%v: exit %d, want 2:\n%s", args, code, out.String())
		}
	}
}

func TestARunCanBeNarrowedToSomeOfTheJobsVenues(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	script := func(v string) string {
		return "echo " + v + " >> " + ran + "; echo 'result " + v + " flat_at_end pass'"
	}
	dir := binDir(t, map[string]string{"bybit": script("bybit"), "aster": script("aster")})
	args := []string{"-bin-dir", dir, "-exchanges", "bybit,aster"}

	t.Setenv(ciaccounts.OnlyEnv, "aster")
	var out bytes.Buffer
	if code := run(context.Background(), args, nil, &out, &out); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
	if got, err := os.ReadFile(ran); err != nil || string(got) != "aster\n" {
		t.Errorf("ran %q, %v; want aster alone", got, err)
	}

	// A venue the job does not have runs nothing, not everything.
	t.Setenv(ciaccounts.OnlyEnv, "okx")
	if code := run(context.Background(), args, nil, &out, &out); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if got, _ := os.ReadFile(ran); string(got) != "aster\n" {
		t.Errorf("a test ran: %q", got)
	}
}
