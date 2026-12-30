package gembocli

// Where notifications are pushed (issue #358): the operator's webhooks. These
// commands keep them at the API, which stores them encrypted and never calls
// one; the notifier service does. An address is a secret, since it usually holds
// a token: it is asked for without echo or read from standard input, never taken
// from a flag or the environment, and never printed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const channelsUsage = `Usage:
  gembo notifications channels list
  gembo notifications channels add webhook -name NAME [-severity S] [-topics T,T] [-minimal] [-url-stdin]
  gembo notifications channels update [-name N] [-enable|-disable] [-severity S] [-topics T,T|all]
                                      [-minimal[=false]] [-new-url [-url-stdin]] [-rotate-secret] ID
  gembo notifications channels test [-wait D] ID
  gembo notifications channels remove [-yes] ID`

const channelListDescription = `
Lists where notifications are pushed besides the inbox, with what waits to be
sent, what was given up in the last day and why the last attempt failed. A
channel's address is not shown, only its host and last characters.
`

const channelAddDescription = `
Adds a webhook: Gembo posts each notification that the channel takes to it, as
JSON, signed by the Standard Webhooks headers. The signing secret is printed
once, here: the receiver checks the signature with it.

The address usually holds a token, so it is asked for without echo, or with
-url-stdin read from standard input:
  printf '%s\n' "$HOOK_URL" | gembo -api prod notifications channels add webhook -name pager -url-stdin
It is never taken from a flag or the environment. It must be https and reach a
public address, unless the API and notifier are told to allow your network.

-severity warning leaves out info, and -severity critical sends only what is
urgent. -topics takes a comma-separated list of topics, or prefixes ending in
".*" such as position.*; without it every topic is sent. -minimal sends only how
urgent a notification is and how to read it.
`

const channelUpdateDescription = `
Changes a channel. -disable stops what waits to be sent to it too, and -enable
starts it again with what happens from then on. -new-url asks for a new address
as "channels add" does, and keeps the signing secret; -rotate-secret makes a new
secret and prints it once. -topics all sends every topic again.
`

const channelTestDescription = `
Sends a test notification to one channel, and waits to say whether the receiver
took it. It is stored in the inbox as read. It is sent ahead of what else waits
and tried once. With -wait 0 it asks and does not wait.

The exit status is 1 when the receiver did not take it, or when that is not
known by the end of the wait.
`

const channelRemoveDescription = `
Removes a channel, with what waits to be sent to it. The inbox keeps every
notification.
`

// defaultTestWait is how long channels test waits for the notifier to send.
const defaultTestWait = 30 * time.Second

// channelAdd is the body of a new channel.
type channelAdd struct {
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	MinSeverity string   `json:"min_severity,omitempty"`
	Topics      []string `json:"topics,omitempty"`
	Minimal     bool     `json:"minimal,omitempty"`
}

// channelChange is what an update changes: what is nil is kept.
type channelChange struct {
	Name         *string   `json:"name,omitempty"`
	Enabled      *bool     `json:"enabled,omitempty"`
	MinSeverity  *string   `json:"min_severity,omitempty"`
	Topics       *[]string `json:"topics,omitempty"`
	Minimal      *bool     `json:"minimal,omitempty"`
	URL          *string   `json:"url,omitempty"`
	RotateSecret bool      `json:"rotate_secret,omitempty"`
}

func (a *app) channels(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("notifications channels needs a subcommand\n\n%s", channelsUsage)
	}
	switch args[0] {
	case "list":
		return a.channelsList(ctx, args[1:])
	case "add":
		if len(args) < 2 || args[1] != "webhook" {
			return usagef("notifications channels add takes the kind of channel: webhook\n\n%s", channelsUsage)
		}
		return a.channelsAddWebhook(ctx, args[2:])
	case "update":
		return a.channelsUpdate(ctx, args[1:])
	case "test":
		return a.channelsTest(ctx, args[1:])
	case "remove":
		return a.channelsRemove(ctx, args[1:])
	}
	return usagef("unknown notifications channels subcommand %q\n\n%s", args[0], channelsUsage)
}

const channelsPath = "/v1/notification-destinations"

func channelPath(id string) string { return channelsPath + "/" + url.PathEscape(id) }

func (a *app) channelsList(ctx context.Context, args []string) error {
	fs := a.flags("notifications channels list", "gembo notifications channels list", channelListDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("notifications channels list takes no argument, not %q", rest[0])
	}
	// at is the API's time of its reply, by which a hold is over or not.
	raw, at, err := a.callAt(ctx, http.MethodGet, channelsPath, nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	if at.IsZero() {
		at = a.now()
	}
	var list []Destination
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("read the channels: %w", err)
	}
	if len(list) == 0 {
		a.printf("No channels. Add one: %s\n", a.command("notifications channels add webhook -name NAME"))
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("NAME\tKIND\tTARGET\tON\tSEVERITY\tTOPICS\tMESSAGE\tPENDING\tFAILED\tDELIVERED\tID")
	for _, d := range list {
		message := "full"
		if d.Minimal {
			message = "minimal"
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s", clean(d.Name), clean(d.Kind), clean(d.Target),
			yesNo(d.Enabled), clean(string(d.MinSeverity)), topicsText(d.Topics), message, d.Pending, d.Failed,
			tsPtr(d.LastDeliveredAt), clean(d.ID))
	}
	tw.flush()
	for _, d := range list {
		if d.DisabledReason != "" {
			fmt.Fprintf(&out, "%s is off: %s\n", clean(d.Name), clean(d.DisabledReason))
		}
		if d.HeldUntil != nil && d.HeldUntil.After(at) {
			fmt.Fprintf(&out, "%s is not sent to before %s, as its receiver asked\n", clean(d.Name), tsPtr(d.HeldUntil))
		}
		if d.LastError != "" {
			fmt.Fprintf(&out, "%s: the last attempt failed: %s\n", clean(d.Name), clean(d.LastError))
		}
	}
	a.write(out.Bytes())
	return nil
}

func topicsText(topics []string) string {
	if len(topics) == 0 {
		return "all"
	}
	return clean(strings.Join(topics, ","))
}

// splitTopics is the topics of a -topics flag. "all" is every topic, an empty
// list that is not nil.
func splitTopics(value string) []string {
	topics := []string{}
	if strings.TrimSpace(value) == "all" {
		return topics
	}
	for t := range strings.SplitSeq(value, ",") {
		if t = strings.TrimSpace(t); t != "" {
			topics = append(topics, t)
		}
	}
	return topics
}

func severityFlag(value string) (string, error) {
	switch s := Severity(strings.TrimSpace(value)); s {
	case SeverityCritical, SeverityWarning, SeverityInfo:
		return string(s), nil
	}
	return "", usagef("-severity %q is not %s, %s or %s", value, SeverityCritical, SeverityWarning, SeverityInfo)
}

// readChannelURL asks for an address, or reads it from standard input. It is
// never part of a message.
func (a *app) readChannelURL(fromStdin bool) (string, error) {
	var value string
	var err error
	if fromStdin {
		value, err = a.readLine()
	} else {
		a.eprint("Webhook URL: ")
		value, err = a.p.ReadPassword()
		a.eprintln()
	}
	if err != nil {
		return "", fmt.Errorf("read the URL: %w", err)
	}
	if value = strings.TrimSpace(value); value == "" {
		return "", errors.New("no URL given")
	}
	return value, nil
}

// urlArgument is said of an address given on the command line. It does not
// repeat it, since it may hold a token.
const urlArgument = "the URL is never given on the command line: it is asked for, or read from standard input with -url-stdin"

func (a *app) channelsAddWebhook(ctx context.Context, args []string) error {
	var name, severity, topics string
	var minimal, urlStdin bool
	fs := a.flags("notifications channels add webhook",
		"gembo notifications channels add webhook -name NAME [-severity S] [-topics T,T] [-minimal] [-url-stdin]",
		channelAddDescription)
	fs.StringVar(&name, "name", "", "a name for the channel (required)")
	fs.StringVar(&severity, "severity", string(SeverityInfo), "the least urgent severity sent: critical, warning or info")
	fs.StringVar(&topics, "topics", "all", "the topics sent, comma-separated, such as position.*,liquidation; all is every one")
	fs.BoolVar(&minimal, "minimal", false, "send only how urgent a notification is and how to read it")
	fs.BoolVar(&urlStdin, "url-stdin", false, "read the URL from standard input instead of asking")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	req := channelAdd{Kind: "webhook", Name: strings.TrimSpace(name), Topics: splitTopics(topics), Minimal: minimal}
	switch {
	case len(rest) > 0:
		return usagef("notifications channels add webhook takes flags only: %s", urlArgument)
	case req.Name == "":
		return usagef("-name is required")
	case !urlStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -url-stdin")
	}
	if req.MinSeverity, err = severityFlag(severity); err != nil {
		return err
	}
	// The API and the session are settled before the address is asked for, and
	// the operator knows where it goes before typing it.
	if _, err := a.api(); err != nil {
		return err
	}
	a.eprintf("Adding a webhook on %s\n", a.target)
	if req.URL, err = a.readChannelURL(urlStdin); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodPost, channelsPath, nil, req)
	if err != nil {
		return fmt.Errorf("add the channel: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var d DestinationReply
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("read the added channel: %w", err)
	}
	a.printf("Added channel %s (id %s) on %s: %s to %s.\n", clean(d.Name), clean(d.ID), a.target, clean(d.Kind), clean(d.Target))
	a.printSecret(d.Secret)
	a.printf("Test it: %s\n", a.command("notifications channels test "+clean(d.ID)))
	return nil
}

func (a *app) printSecret(secret string) {
	if secret != "" {
		a.printf("Signing secret, shown only now:\n  %s\n", clean(secret))
	}
}

// oneChannelID is the one argument of a command on a channel. An address in its
// place is refused before anything is sent, so that it is in no request's path.
func oneChannelID(command string, rest []string) (string, error) {
	for _, arg := range rest {
		if strings.Contains(arg, "://") {
			return "", usagef("%s takes a channel ID: %s", command, urlArgument)
		}
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s takes one channel ID", command)
	}
	return strings.TrimSpace(rest[0]), nil
}

func (a *app) channelsUpdate(ctx context.Context, args []string) error {
	var name, severity, topics string
	var enable, disable, minimal, newURL, urlStdin, rotate bool
	fs := a.flags("notifications channels update",
		"gembo notifications channels update [flags] ID", channelUpdateDescription)
	fs.StringVar(&name, "name", "", "the new name")
	fs.BoolVar(&enable, "enable", false, "switch it on")
	fs.BoolVar(&disable, "disable", false, "switch it off, and give up what waits to be sent to it")
	fs.StringVar(&severity, "severity", "", "the least urgent severity sent: critical, warning or info")
	fs.StringVar(&topics, "topics", "", "the topics sent, comma-separated; all is every one")
	fs.BoolVar(&minimal, "minimal", false, "send only how urgent a notification is; -minimal=false sends it whole")
	fs.BoolVar(&newURL, "new-url", false, "replace the URL: ask for the new one")
	fs.BoolVar(&urlStdin, "url-stdin", false, "with -new-url, read it from standard input instead of asking")
	fs.BoolVar(&rotate, "rotate-secret", false, "make a new signing secret and print it once")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneChannelID("notifications channels update", rest)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	change := channelChange{RotateSecret: rotate}
	switch {
	case enable && disable:
		return usagef("give -enable or -disable, not both")
	case urlStdin && !newURL:
		return usagef("-url-stdin reads a new URL: add -new-url")
	case newURL && !urlStdin && a.p.ReadPassword == nil:
		return usagef("standard input is not a terminal: pass -url-stdin")
	case given["name"] && strings.TrimSpace(name) == "":
		return usagef("-name must not be empty")
	case given["topics"] && strings.TrimSpace(topics) == "":
		return usagef("-topics must not be empty: all is every topic")
	}
	if given["name"] {
		n := strings.TrimSpace(name)
		change.Name = &n
	}
	if enable || disable {
		change.Enabled = &enable
	}
	if given["severity"] {
		s, err := severityFlag(severity)
		if err != nil {
			return err
		}
		change.MinSeverity = &s
	}
	if given["topics"] {
		t := splitTopics(topics)
		change.Topics = &t
	}
	if given["minimal"] {
		change.Minimal = &minimal
	}
	if change == (channelChange{}) && !newURL {
		return usagef("nothing to change: give -name, -enable, -disable, -severity, -topics, -minimal, -new-url or -rotate-secret")
	}
	if newURL {
		// The operator knows which channel, and where, before typing it.
		stored, err := a.storedChannel(ctx, id)
		if err != nil {
			return err
		}
		a.eprintf("Replacing the URL of channel %s (%s) on %s\n", clean(stored.Name), clean(stored.Target), a.target)
		value, err := a.readChannelURL(urlStdin)
		if err != nil {
			return err
		}
		change.URL = &value
	}
	raw, err := a.call(ctx, http.MethodPut, channelPath(id), nil, change)
	if err != nil {
		return fmt.Errorf("update the channel: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var d DestinationReply
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("read the updated channel: %w", err)
	}
	a.printf("Updated channel %s on %s: %s to %s, %s, severity %s, topics %s.\n", clean(d.Name), a.target,
		clean(d.Kind), clean(d.Target), onOff(d.Enabled), clean(string(d.MinSeverity)), topicsText(d.Topics))
	a.printSecret(d.Secret)
	return nil
}

// storedChannel reads the channel with this ID.
func (a *app) storedChannel(ctx context.Context, id string) (Destination, error) {
	raw, err := a.call(ctx, http.MethodGet, channelsPath, nil, nil)
	if err != nil {
		return Destination{}, fmt.Errorf("list the channels: %w", err)
	}
	var list []Destination
	if err := json.Unmarshal(raw, &list); err != nil {
		return Destination{}, fmt.Errorf("read the channels: %w", err)
	}
	for _, d := range list {
		if d.ID == id {
			return d, nil
		}
	}
	return Destination{}, fmt.Errorf("%s is not one of your channels: see %q", clean(id), a.command("notifications channels list"))
}

func (a *app) channelsRemove(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("notifications channels remove", "gembo notifications channels remove [-yes] ID", channelRemoveDescription)
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneChannelID("notifications channels remove", rest)
	if err != nil {
		return err
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	d, err := a.storedChannel(ctx, id)
	if err != nil {
		return err
	}
	if !yes {
		question := fmt.Sprintf("What waits to be sent to it is not sent.\nRemove the channel %s (%s, id %s) from %s?",
			clean(d.Name), clean(d.Target), clean(d.ID), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodDelete, channelPath(d.ID), nil, nil)
	if err != nil {
		return fmt.Errorf("remove the channel: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	a.printf("Removed the channel %s from %s.\n", clean(d.Name), a.target)
	return nil
}

func (a *app) channelsTest(ctx context.Context, args []string) error {
	var wait time.Duration
	fs := a.flags("notifications channels test", "gembo notifications channels test [-wait D] ID", channelTestDescription)
	fs.DurationVar(&wait, "wait", defaultTestWait, "how long to wait to say whether it arrived; 0 does not wait")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneChannelID("notifications channels test", rest)
	if err != nil {
		return err
	}
	if wait < 0 {
		return usagef("-wait must not be negative")
	}
	raw, err := a.call(ctx, http.MethodPost, channelPath(id)+"/test", nil, nil)
	if err != nil {
		return fmt.Errorf("test the channel: %w", err)
	}
	var asked TestReply
	if err := json.Unmarshal(raw, &asked); err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	show := a.command("notifications show " + clean(asked.NotificationID))
	if wait == 0 {
		if a.asJSON {
			return a.emit(raw)
		}
		a.printf("Asked for a test. See how it goes: %s\n", show)
		return nil
	}

	shown, sent, err := a.awaitTest(ctx, asked.NotificationID, wait)
	if err != nil {
		return err
	}
	// The exit status is the verdict. With -json the notification is printed,
	// with its delivery, or what the API answered when there is none yet.
	if a.asJSON {
		out := shown
		if out == nil {
			out = raw
		}
		if err := a.emit(out); err != nil {
			return err
		}
		if sent != nil && sent.State == DeliveryDelivered {
			return nil
		}
		return errReported
	}
	switch {
	case sent == nil:
		return fmt.Errorf("no delivery of the test after %s: is the notifier running? See %q later", wait, show)
	case sent.State == DeliveryDelivered:
		a.printf("Delivered to %s.\n", clean(sent.Destination))
		return nil
	case sent.State == DeliveryFailed:
		return fmt.Errorf("the test was not delivered to %s: %s", clean(sent.Destination), clean(sent.LastError))
	}
	return fmt.Errorf("the test is not delivered to %s yet: see %q later", clean(sent.Destination), show)
}

// awaitTest reads the test's notification until its delivery is settled, for at
// most wait. The notification is there once the notifier has taken it. Both are
// nil when it has not by then.
func (a *app) awaitTest(ctx context.Context, id string, wait time.Duration) (json.RawMessage, *Delivery, error) {
	waiting, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var last json.RawMessage
	var sent *Delivery
	for {
		raw, err := a.call(waiting, http.MethodGet, "/v1/notifications/"+url.PathEscape(id), nil, nil)
		switch {
		case err == nil:
			var n Notification
			if err := json.Unmarshal(raw, &n); err != nil {
				return nil, nil, fmt.Errorf("read the test: %w", err)
			}
			if len(n.Deliveries) > 0 {
				last, sent = raw, &n.Deliveries[0]
				if sent.State == DeliveryDelivered || sent.State == DeliveryFailed {
					return last, sent, nil
				}
			}
		case waiting.Err() != nil:
		case !notFound(err) && !passingFailure(err):
			return nil, nil, err
		}
		select {
		case <-waiting.Done():
			return last, sent, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

func notFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}
