package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRealMainRefusesWhatItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
		code int
	}{
		{"no session file", nil, "-session-file is required", 2},
		{"an argument it does not take", []string{"-session-file", "s.json", "extra"}, "-session-file is required, and takes no other argument", 2},
		{"a flag it does not have", []string{"-no-such-flag"}, "flag provided but not defined", 2},
		{"a web origin that is a wildcard", []string{"-session-file", "s.json", "-web-origin", "https://*.example.com"}, "wildcard", 2},
		{"a web origin that is plain http off this machine", []string{"-session-file", "s.json", "-web-origin", "http://gembo.example.com"}, "plain http", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := realMain(tc.args, &stdout, &stderr); code != tc.code {
				t.Errorf("exit status = %d, want %d", code, tc.code)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr = %q, want it to say %q", stderr.String(), tc.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing: the sign-in is in the file and never printed", stdout.String())
			}
		})
	}
}
