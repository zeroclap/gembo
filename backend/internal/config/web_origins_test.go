package config

import (
	"slices"
	"strings"
	"testing"
)

func TestWebOriginsAreNormalisedToWhatABrowserSends(t *testing.T) {
	cfg := Config{Server: ServerConfig{WebOrigins: []string{
		"http://localhost:3000",
		"HTTP://LocalHost:3000/", // the same origin, written another way
		"http://127.0.0.1:13000",
		"http://[::1]:3000",
		"https://Gembo.Example.com",
		"https://gembo.example.com:443", // the default port is not sent
		"https://ops.example.com:8443",
	}}}
	got, err := cfg.WebOriginList()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"http://localhost:3000",
		"http://127.0.0.1:13000",
		"http://[::1]:3000",
		"https://gembo.example.com",
		"https://ops.example.com:8443",
	}
	if !slices.Equal(got, want) {
		t.Errorf("WebOriginList = %v, want %v", got, want)
	}
}

func TestNoWebOriginsIsNone(t *testing.T) {
	got, err := (&Config{}).WebOriginList()
	if err != nil || len(got) != 0 {
		t.Errorf("WebOriginList = %v, %v: want none and no error, so that the API issues no session", got, err)
	}
}

func TestAnOriginThatCouldLetAnotherSiteIntoASessionIsRefused(t *testing.T) {
	tests := []struct {
		origin string
		want   string
	}{
		{"", "empty"},
		{"*", "wildcard"},
		{"https://*.example.com", "wildcard"},
		{"localhost:3000", "http:// or https://"},
		{"ftp://localhost", "http:// or https://"},
		{"https://", "no host"},
		{"https://gembo.example.com/app", "a scheme, a host"},
		{"https://gembo.example.com?x=1", "a scheme, a host"},
		{"https://user:pass@gembo.example.com", "a scheme, a host"},
		{"http://gembo.example.com", "plain http"},
		{"http://192.168.1.10:3000", "plain http"},
		{"http://localhost.evil.example", "plain http"},
	}
	for _, tt := range tests {
		t.Run(tt.origin, func(t *testing.T) {
			cfg := Config{Server: ServerConfig{WebOrigins: []string{"http://localhost:3000", tt.origin}}}
			_, err := cfg.WebOriginList()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("WebOriginList with %q: error = %v, want one that says %q", tt.origin, err, tt.want)
			}
			if err != nil && !strings.Contains(err.Error(), "GEMBO_WEB_ORIGINS") {
				t.Errorf("error %q does not name the setting", err)
			}
		})
	}
}

func TestWebOriginsAreReadFromTheEnvironment(t *testing.T) {
	t.Setenv("GEMBO_WEB_ORIGINS", " http://localhost:3000 , https://gembo.example.com ,")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	got, err := cfg.WebOriginList()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"http://localhost:3000", "https://gembo.example.com"}
	if !slices.Equal(got, want) {
		t.Errorf("origins = %v, want %v", got, want)
	}
}
