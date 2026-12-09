// Package egressip checks that this process leaves for the internet from the
// address the CI test accounts' keys are bound to (issues #72, #74).
//
// The private CI job runs inside a VPC network and leaves through one reserved
// address (infra/ci-private). The check runs before any key is used, so a job
// that left from another address, or from none yet, uses no key. It is shared by
// private-smoke and e2e-private, which both take the address as -expect-ip.
package egressip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
)

// Defaults of the command-line flags that carry the check.
const (
	// DefaultURL answers with the caller's public IP as plain text.
	DefaultURL = "https://ifconfig.co/ip"

	// DefaultWait: a Cloud Run job whose traffic goes through a VPC network can
	// start a minute or more before it can reach anything, so the check waits.
	DefaultWait = 3 * time.Minute
	// DefaultAttempt bounds one request, so that a connection that hangs does
	// not use up the wait.
	DefaultAttempt = 10 * time.Second
	// DefaultPause is the pause after the first request that fails. It grows
	// from there to maxPause, so that the IP service is not hammered.
	DefaultPause = time.Second

	maxPause = 15 * time.Second
)

// Check says what to ask and what answer to accept.
type Check struct {
	// URL answers with the caller's public IP as plain text.
	URL string
	// Want is the only address that passes.
	Want net.IP
	// Attempt limits one request.
	Attempt time.Duration
	// Pause is the first wait between requests.
	Pause time.Duration
}

// WithDefaults returns c with every unset field at its default.
func (c Check) WithDefaults() Check {
	if c.URL == "" {
		c.URL = DefaultURL
	}
	if c.Attempt <= 0 {
		c.Attempt = DefaultAttempt
	}
	if c.Pause <= 0 {
		c.Pause = DefaultPause
	}
	return c
}

// Wait asks until this process is seen at c.Want, or ctx ends, and returns the
// last error then. Every other answer is asked again: before the job's network
// is up, neither an error nor another address says what it will be.
func Wait(ctx context.Context, c Check) error {
	c = c.WithDefaults()
	for pause := c.Pause; ; pause = min(time.Duration(float64(pause)*math.Phi), maxPause) {
		attempt, cancel := context.WithTimeout(ctx, c.Attempt)
		err := once(attempt, c.URL, c.Want)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// once fails unless url sees this process at the address want.
func once(ctx context.Context, url string, want net.IP) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build egress IP request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch egress IP: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch egress IP: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return fmt.Errorf("read egress IP: %w", err)
	}
	if !want.Equal(net.ParseIP(strings.TrimSpace(string(body)))) {
		return errors.New("egress IP is not the expected one")
	}
	return nil
}

// Parse reads the value of an -expect-ip flag. An empty or malformed value is an
// error and never switches the check off: it is what a job sends when the
// address it was meant to carry is missing.
func Parse(value string) (net.IP, error) {
	ip := net.ParseIP(value)
	if ip == nil {
		return nil, fmt.Errorf("-expect-ip %q is not an IP address", value)
	}
	return ip, nil
}
