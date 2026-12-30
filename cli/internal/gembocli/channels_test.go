package gembocli

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	channelID   = "33333333-3333-3333-3333-333333333333"
	channelRead = "GET /v1/notification-destinations"
	channelAdds = "POST /v1/notification-destinations"
	channelPut  = "PUT /v1/notification-destinations/{id}"
	channelDrop = "DELETE /v1/notification-destinations/{id}"
	channelPing = "POST /v1/notification-destinations/{id}/test"
	noteRoute   = "GET /v1/notifications/{id}"

	hook          = "https://hooks.example.com/services/T000/abcdefgh1234"
	signingSecret = "whsec_c2VjcmV0c2VjcmV0c2VjcmV0c2VjcmV0MTI="
)

func pager() Destination {
	return Destination{ID: channelID, Kind: "webhook", Name: "pager", Target: "hooks.example.com/…1234",
		Enabled: true, MinSeverity: SeverityInfo, Topics: []string{}}
}

func TestChannelsList(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(channelRead, http.StatusOK, []Destination{})
	r := f.run("", "notifications", "channels", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "No channels.", "notifications channels add webhook")

	held := apiNow.Add(time.Hour)
	off := pager()
	off.Name, off.Enabled, off.DisabledReason = "old\x1b[2J", false, "the receiver answered that it is gone"
	busy := pager()
	busy.MinSeverity, busy.Topics, busy.Minimal = SeverityCritical, []string{"position.*"}, true
	busy.Pending, busy.Failed, busy.LastError, busy.HeldUntil = 3, 2, "HTTP 503", &held
	f = newFakeAPI(t)
	f.onData(channelRead, http.StatusOK, []Destination{busy, off})
	r = f.run("", "notifications", "channels", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "pager", "hooks.example.com/…1234", "critical", "position.*", "minimal",
		"all", "full", "is off: the receiver answered that it is gone", "as its receiver asked",
		"the last attempt failed: HTTP 503")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
}

// The address is asked for without echo, after the operator has been told where
// it goes, and nothing gembo writes holds it.
func TestChannelsAddAsksForTheURLAndShowsTheSecretOnce(t *testing.T) {
	added := DestinationReply{Destination: pager(), Secret: signingSecret}
	f := newFakeAPI(t)
	f.onData(channelAdds, http.StatusOK, added)
	term := &terminal{secrets: []string{" " + hook + " "}}
	r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "notifications", "channels", "add", "webhook",
		"-name", "pager", "-severity", "warning", "-topics", "position.*, liquidation", "-minimal")
	wantCode(t, r, 0)
	if term.reads != 1 || !strings.Contains(term.seen[0], "Adding a webhook on ") || !strings.Contains(term.seen[0], "Webhook URL: ") {
		t.Errorf("asked after saying %q", term.seen)
	}
	want := `{"kind":"webhook","name":"pager","url":"` + hook + `","min_severity":"warning","topics":["position.*","liquidation"],"minimal":true}`
	if got := f.asked()[0].Body; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
	mustContain(t, "stdout", r.stdout, "Added channel pager", signingSecret, "shown only now",
		"notifications channels test "+channelID)
	mustNotContain(t, "output", r.stdout+r.stderr, "services/T000")

	// From standard input, with the defaults.
	f = newFakeAPI(t)
	f.onData(channelAdds, http.StatusOK, added)
	r = f.run(hook+"\n", "-json", "notifications", "channels", "add", "webhook", "-name", "pager", "-url-stdin")
	wantCode(t, r, 0)
	want = `{"kind":"webhook","name":"pager","url":"` + hook + `","min_severity":"info"}`
	if got := f.asked()[0].Body; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
	mustContain(t, "stdout", r.stdout, signingSecret)
}

func TestChannelsAddThatSendsNothing(t *testing.T) {
	for _, tt := range []struct {
		stdin string
		args  []string
		code  int
		says  string
	}{
		{"", []string{hook}, 2, "never given on the command line"},
		{"", []string{"-name", "a", hook}, 2, "never given on the command line"},
		{"", []string{"-url-stdin"}, 2, "-name is required"},
		{"", []string{"-name", "a"}, 2, "pass -url-stdin"},
		{"", []string{"-name", "a", "-url-stdin", "-severity", "loud"}, 2, "-severity"},
		{"", []string{"-name", "a", "-url-stdin"}, 1, "read the URL"},
		{"\n", []string{"-name", "a", "-url-stdin"}, 1, "no URL given"},
	} {
		f := newFakeAPI(t)
		r := f.run(tt.stdin, append([]string{"notifications", "channels", "add", "webhook"}, tt.args...)...)
		wantCode(t, r, tt.code)
		mustContain(t, "stderr", r.stderr, tt.says)
		mustNotContain(t, "output", r.stdout+r.stderr, "services/T000")
		if len(f.asked()) != 0 {
			t.Errorf("%v sent %+v", tt.args, f.asked())
		}
	}
}

// An address where a channel ID belongs is refused before any request, so that
// it is in no request's path.
func TestChannelCommandsRefuseAURLForAnID(t *testing.T) {
	for _, args := range [][]string{
		{"update", "-new-url", hook},
		{"update", "-new-url", hook, channelID},
		{"test", hook},
		{"remove", "-yes", hook},
	} {
		f := newFakeAPI(t)
		r := f.run("", append([]string{"notifications", "channels"}, args...)...)
		wantCode(t, r, 2)
		mustNotContain(t, "output", r.stdout+r.stderr, "services/T000")
		if len(f.asked()) != 0 {
			t.Errorf("%v sent %+v", args, f.asked())
		}
	}
}

func TestChannelsUpdate(t *testing.T) {
	for _, tt := range []struct {
		args []string
		body string
	}{
		{[]string{"-disable"}, `{"enabled":false}`},
		{[]string{"-enable", "-name", "b"}, `{"name":"b","enabled":true}`},
		{[]string{"-severity", "critical", "-topics", "all"}, `{"min_severity":"critical","topics":[]}`},
		{[]string{"-topics", "halt"}, `{"topics":["halt"]}`},
		{[]string{"-minimal=false"}, `{"minimal":false}`},
		{[]string{"-rotate-secret"}, `{"rotate_secret":true}`},
	} {
		f := newFakeAPI(t)
		f.onData(channelPut, http.StatusOK, DestinationReply{Destination: pager()})
		r := f.run("", append(append([]string{"notifications", "channels", "update"}, tt.args...), channelID)...)
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "Updated channel pager", "topics all")
		mustNotContain(t, "stdout", r.stdout, "Signing secret")
		got := f.asked()
		if len(got) != 1 || got[0].Body != tt.body || got[0].Path != "/v1/notification-destinations/"+channelID {
			t.Errorf("%v asked %+v, want %s", tt.args, got, tt.body)
		}
	}

	// A new address: the channel is named before it is asked for.
	f := newFakeAPI(t)
	f.onData(channelRead, http.StatusOK, []Destination{pager()})
	f.onData(channelPut, http.StatusOK, DestinationReply{Destination: pager(), Secret: signingSecret})
	term := &terminal{secrets: []string{hook}}
	r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "notifications", "channels", "update", "-new-url", "-rotate-secret", channelID)
	wantCode(t, r, 0)
	if term.reads != 1 || !strings.Contains(term.seen[0], "Replacing the URL of channel pager") {
		t.Errorf("asked after saying %q", term.seen)
	}
	if got := f.askedFor("PUT", "/v1/notification-destinations/")[0].Body; got != `{"url":"`+hook+`","rotate_secret":true}` {
		t.Errorf("sent %s", got)
	}
	mustContain(t, "stdout", r.stdout, signingSecret)
	mustNotContain(t, "output", r.stdout+r.stderr, "services/T000")

	for _, args := range []string{
		"update " + channelID, "update -enable -disable " + channelID, "update -url-stdin " + channelID,
		"update -new-url " + channelID, "update -name= " + channelID, "update -topics= " + channelID,
		"update -severity loud " + channelID, "update -enable", "update -enable a b",
		"", "bogus", "add", "add telegram", "list extra", "test", "test a b", "test -wait -1s a", "remove",
	} {
		f := newFakeAPI(t)
		r := f.run("", append([]string{"notifications", "channels"}, strings.Fields(args)...)...)
		wantCode(t, r, 2)
		if len(f.asked()) != 0 {
			t.Errorf("%q sent %+v", args, f.asked())
		}
	}
}

func TestChannelsRemove(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(channelRead, http.StatusOK, []Destination{pager()})
	f.onData(channelDrop, http.StatusOK, DestinationReply{Destination: pager()})
	r := f.run("n\n", "notifications", "channels", "remove", channelID)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "Remove the channel pager", "nothing was sent")
	if len(f.askedFor("DELETE", "/")) != 0 {
		t.Fatal("removed without a yes")
	}
	r = f.run("y\n", "notifications", "channels", "remove", channelID)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Removed the channel pager")
	if got := f.askedFor("DELETE", "/"); len(got) != 1 || got[0].Path != "/v1/notification-destinations/"+channelID {
		t.Errorf("asked %+v", got)
	}
	r = f.run("", "-json", "notifications", "channels", "remove", "-yes", channelID)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"id": "`+channelID+`"`)
	r = f.run("", "-json", "notifications", "channels", "remove", channelID)
	wantCode(t, r, 2)
	r = f.run("", "notifications", "channels", "remove", "-yes", "another")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not one of your channels")
}

func testOf(state DeliveryState, errText string) Notification {
	return Notification{ID: notificationID, Title: "Test of pager",
		Deliveries: []Delivery{{Destination: "pager", Kind: "webhook", State: state, LastError: errText, Attempts: 1}}}
}

func TestChannelsTestSaysWhetherItArrived(t *testing.T) {
	was := pollEvery
	pollEvery = time.Millisecond
	t.Cleanup(func() { pollEvery = was })
	test := []string{"notifications", "channels", "test", channelID}

	for _, tt := range []struct {
		reply Notification
		code  int
		out   string
		says  string
	}{
		{testOf(DeliveryDelivered, ""), 0, "Delivered to pager.", ""},
		{testOf(DeliveryFailed, "HTTP 500"), 1, "", "was not delivered to pager: HTTP 500"},
	} {
		// The notification is not there until the notifier has taken it.
		reads := 0
		f := newFakeAPI(t)
		f.onData(channelPing, http.StatusOK, TestReply{NotificationID: notificationID})
		f.on(noteRoute, func(w http.ResponseWriter, _ *http.Request) {
			if reads++; reads < 3 {
				fail(w, http.StatusNotFound, "not_found", "notification not found")
				return
			}
			reply(w, http.StatusOK, tt.reply)
		})
		r := f.run("", test...)
		wantCode(t, r, tt.code)
		mustContain(t, "stdout", r.stdout, tt.out)
		mustContain(t, "stderr", r.stderr, tt.says)
	}

	f := newFakeAPI(t)
	f.onData(channelPing, http.StatusOK, TestReply{NotificationID: notificationID})
	f.on(noteRoute, func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "notification not found")
	})
	r := f.run("", "notifications", "channels", "test", "-wait", "20ms", channelID)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "is the notifier running?", "notifications show "+notificationID)
	r = f.run("", "-json", "notifications", "channels", "test", "-wait", "20ms", channelID)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, `"notification_id"`)

	f = newFakeAPI(t)
	f.onData(channelPing, http.StatusOK, TestReply{NotificationID: notificationID})
	r = f.run("", "notifications", "channels", "test", "-wait", "0", channelID)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Asked for a test", notificationID)
	if len(f.asked()) != 1 {
		t.Errorf("waited: %+v", f.asked())
	}

	f = newFakeAPI(t)
	f.on(channelPing, func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "destination_disabled", "the channel is off: switch it on to test it")
	})
	r = f.run("", test...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "switch it on")
}

func TestNotificationsShowSaysWhereItWasPushed(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(noteRoute, http.StatusOK, testOf(DeliveryFailed, "HTTP 500\x1b"))
	r := f.run("", "notifications", "show", notificationID)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Pushed to:", "pager", "failed", "HTTP 500")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
}
