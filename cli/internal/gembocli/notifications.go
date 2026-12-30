package gembocli

// The inbox (issue #356): what happened to the operator's positions, which the
// notifier service stores for each user. These commands read it, mark it read
// and keep where it is pushed (channels.go), when a leg near liquidation is told
// about (liquidation_warnings.go) and when a rule that is close is
// (rule_warnings.go); nothing here sends anything itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const notificationsUsage = `Usage:
  gembo notifications list [-unread] [-severity S] [-limit N] [-before NUMBER] [-watch]
  gembo notifications show ID
  gembo notifications read ID...
  gembo notifications read -all
  gembo notifications channels list|add webhook|update|test|remove
  gembo notifications liquidation-warnings [-warn PCT] [-urgent PCT]
  gembo notifications rule-warnings [-funding PCT|off] [-spread PCT|off]`

const notificationListDescription = `
Lists the inbox, the newest first: liquidations, legs near liquidation, legs lost,
closes and opens that failed, margin transfers, halts, positions opened and
closed, and entries and exits by rules: ended, close or held. -severity warning
leaves out info, and -severity critical shows only what is urgent. NUMBER of the
last row is what -before takes for the older ones.

The notifier service fills the inbox. When it has not been seen for a while the
list says so and the exit status is 1: nothing new reaches the inbox meanwhile.
`

const notificationShowDescription = `
Shows one notification: its text, the position and deal it is about, the figures,
when there is one the error of the venue or of Gembo behind it, and how its
delivery to each channel went.
`

const notificationReadDescription = `
Marks the named notifications read, or with -all every unread one. It marks none
when one of the IDs is not yours.
`

const (
	defaultNotificationLimit = 20
	maxNotificationLimit     = 500
	// notifierStaleAfter is how long notifier may be silent before the inbox is
	// said to be behind.
	notifierStaleAfter = time.Minute
)

func (a *app) notifications(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("notifications needs a subcommand\n\n%s", notificationsUsage)
	}
	switch args[0] {
	case "list":
		return a.notificationsList(ctx, args[1:])
	case "show":
		return a.notificationsShow(ctx, args[1:])
	case "read":
		return a.notificationsMarkRead(ctx, args[1:])
	case "channels":
		return a.channels(ctx, args[1:])
	case "liquidation-warnings":
		return a.liquidationWarnings(ctx, args[1:])
	case "rule-warnings":
		return a.ruleWarnings(ctx, args[1:])
	}
	return usagef("unknown notifications subcommand %q\n\n%s", args[0], notificationsUsage)
}

func (a *app) notificationsList(ctx context.Context, args []string) error {
	var (
		unread   bool
		severity string
		limit    int
		before   int64
		watch    watchFlags
	)
	fs := a.flags("notifications list",
		"gembo notifications list [-unread] [-severity S] [-limit N] [-before NUMBER] [-watch]",
		notificationListDescription+watchDescription)
	fs.BoolVar(&unread, "unread", false, "only those not marked read")
	fs.StringVar(&severity, "severity", "", "the least urgent severity wanted: critical, warning or info")
	fs.IntVar(&limit, "limit", defaultNotificationLimit, "how many, at most "+strconv.Itoa(maxNotificationLimit))
	fs.Int64Var(&before, "before", 0, "only those numbered lower than this, for older ones")
	watch.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("notifications list takes flags only, not %q", rest[0])
	}
	if err := watch.check(fs); err != nil {
		return err
	}
	query := url.Values{}
	switch s := Severity(strings.TrimSpace(severity)); s {
	case "":
	case SeverityCritical, SeverityWarning, SeverityInfo:
		query.Set("severity", string(s))
	default:
		return usagef("-severity %q is not %s, %s or %s", severity, SeverityCritical, SeverityWarning, SeverityInfo)
	}
	if limit < 1 || limit > maxNotificationLimit {
		return usagef("-limit must be from 1 to %d, not %d", maxNotificationLimit, limit)
	}
	query.Set("limit", strconv.Itoa(limit))
	if unread {
		query.Set("unread", "true")
	}
	switch {
	case flagSet(fs, "before") && before < 1:
		return usagef("-before must be a notification's number, not %d", before)
	case before > 0:
		query.Set("before", strconv.FormatInt(before, 10))
	}
	return a.printOrWatch(ctx, watch, func(ctx context.Context) (reading, error) {
		return a.readNotifications(ctx, query)
	})
}

// readNotifications is one reading of the list.
func (a *app) readNotifications(ctx context.Context, query url.Values) (reading, error) {
	reply, err := a.callReply(ctx, http.MethodGet, "/v1/notifications", query, nil)
	if err != nil {
		return reading{}, err
	}
	var list NotificationList
	if err := json.Unmarshal(reply.data, &list); err != nil {
		return reading{}, fmt.Errorf("read the notifications: %w", err)
	}
	var out bytes.Buffer
	if len(list.Notifications) == 0 {
		fmt.Fprintln(&out, "No notifications.")
	} else {
		tw := newTable(&out)
		tw.row("NUMBER\tAT\tSEVERITY\tREAD\tTITLE\tID")
		for _, n := range list.Notifications {
			read := "no"
			if n.ReadAt != nil {
				read = "yes"
			}
			tw.row("%d\t%s\t%s\t%s\t%s\t%s", n.Number, ts(n.OccurredAt), clean(string(n.Severity)), read,
				clean(n.Title), clean(n.ID))
		}
		tw.flush()
	}
	fmt.Fprintf(&out, "%d unread.\n", list.Unread)
	if reply.next != "" {
		older := "notifications list"
		if query.Get("unread") != "" {
			older += " -unread"
		}
		if s := query.Get("severity"); s != "" {
			older += " -severity " + s
		}
		fmt.Fprintf(&out, "Older ones: %s\n", a.command(older+" -before "+clean(reply.next)))
	}
	return reading{text: out.Bytes(), data: reply.data, warning: notifierWarning(list.NotifierSeenAt, reply.at, a.now())}, nil
}

// notifierWarning says that the inbox is behind, by the API's clock when the
// reply states it.
func notifierWarning(seen *time.Time, at, now time.Time) string {
	if at.IsZero() {
		at = now
	}
	switch {
	case seen == nil:
		return "notifier has never run: nothing reaches the inbox until it does"
	case at.Sub(*seen) > notifierStaleAfter:
		return fmt.Sprintf("notifier was last seen %s ago: what happened since is not in the inbox yet", spanText(at.Sub(*seen)))
	}
	return ""
}

func (a *app) notificationsShow(ctx context.Context, args []string) error {
	fs := a.flags("notifications show", "gembo notifications show ID", notificationShowDescription)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return usagef("notifications show takes one ID")
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/notifications/"+url.PathEscape(rest[0]), nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var n Notification
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("read the notification: %w", err)
	}
	var out bytes.Buffer
	fmt.Fprintln(&out, clean(n.Title))
	fmt.Fprintln(&out, clean(n.Body))
	fmt.Fprintln(&out)
	tw := newTable(&out)
	row := func(name, value string) {
		if value != "" {
			tw.row("%s\t%s", name, value)
		}
	}
	row("severity", clean(string(n.Severity)))
	row("topic", clean(string(n.Topic)))
	row("happened", ts(n.OccurredAt))
	if n.ReadAt != nil {
		row("read", ts(*n.ReadAt))
	} else {
		row("read", "no")
	}
	row("symbol", clean(n.Symbol))
	row("venue", clean(n.Venue))
	row("position", clean(n.PositionID))
	row("deal", clean(n.DealID))
	if data := clean(string(n.Data)); data != "{}" {
		row("figures", data)
	}
	row("error", clean(n.Detail))
	row("id", clean(n.ID))
	tw.flush()
	if len(n.Deliveries) > 0 {
		fmt.Fprintln(&out, "\nPushed to:")
		tw = newTable(&out)
		tw.row("CHANNEL\tSTATE\tATTEMPTS\tDELIVERED\tNEXT TRY\tERROR")
		for _, d := range n.Deliveries {
			tw.row("%s\t%s\t%d\t%s\t%s\t%s", clean(d.Destination), clean(string(d.State)), d.Attempts,
				tsPtr(d.DeliveredAt), tsPtr(d.NextAttemptAt), orDash(d.LastError))
		}
		tw.flush()
	}
	if n.PositionID != "" {
		fmt.Fprintf(&out, "\nThe position: %s\n", a.command("positions show "+clean(n.PositionID)))
	}
	a.write(out.Bytes())
	return nil
}

func (a *app) notificationsMarkRead(ctx context.Context, args []string) error {
	var all bool
	fs := a.flags("notifications read", "gembo notifications read ID...|-all", notificationReadDescription)
	fs.BoolVar(&all, "all", false, "every unread notification")
	ids, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	switch {
	case all && len(ids) > 0:
		return usagef("notifications read takes IDs or -all, not both")
	case !all && len(ids) == 0:
		return usagef("notifications read needs an ID, or -all")
	}
	body := struct {
		IDs []string `json:"ids,omitempty"`
		All bool     `json:"all,omitempty"`
	}{ids, all}
	raw, err := a.call(ctx, http.MethodPost, "/v1/notifications/read", nil, body)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var done NotificationsRead
	if err := json.Unmarshal(raw, &done); err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	a.printf("Marked %d read.\n", done.Marked)
	return nil
}
