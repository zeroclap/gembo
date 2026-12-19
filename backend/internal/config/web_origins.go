package config

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// WebOriginList returns server.web_origins as the origins a browser sends in its
// Origin header, each once, or the first reason one cannot be used (issue #275).
//
// An origin is a scheme, a host and perhaps a port, and nothing else: no path,
// query, fragment or credentials, and no wildcard, since a session cookie is
// accepted only from an origin that was named. Plain http is accepted only for
// this machine (localhost or a loopback address), where browsers still keep a
// Secure cookie; everywhere else the session needs https.
func (c *Config) WebOriginList() ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range c.Server.WebOrigins {
		origin, err := NormalizeWebOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("server.web_origins (GEMBO_WEB_ORIGINS): %w", err)
		}
		if !seen[origin] {
			seen[origin] = true
			out = append(out, origin)
		}
	}
	return out, nil
}

// NormalizeWebOrigin returns raw as a browser writes it in an Origin header
// (lower case, the default port left out), or says why it is not an origin the
// API may accept a session from.
func NormalizeWebOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("an origin is empty")
	}
	if strings.Contains(raw, "*") {
		return "", fmt.Errorf("origin %q holds a wildcard: name each origin", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("origin %q is not a URL", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("origin %q must start with http:// or https://", raw)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("origin %q has no host", raw)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("origin %q must be a scheme, a host and perhaps a port, such as https://gembo.example.com", raw)
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "http" && !isLoopbackHost(host) {
		return "", fmt.Errorf("origin %q is plain http: only localhost and loopback addresses may use it, since the session cookie is Secure", raw)
	}

	port := u.Port()
	if port == "" || (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") { // an IPv6 address is written in brackets
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return u.Scheme + "://" + host, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
