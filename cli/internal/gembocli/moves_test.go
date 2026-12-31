package gembocli

import (
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func quickPoll(t *testing.T) {
	t.Helper()
	was := pollEvery
	pollEvery = time.Millisecond
	t.Cleanup(func() { pollEvery = was })
}

func aCall(state string) MoveCall {
	return MoveCall{N: 1, FromName: "bybit main", FromWallet: "funding", ToName: "bybit main", ToWallet: "trading",
		Amount: decimal.NewFromInt(5), KeyName: "bybit main", KeyTitle: "moves", State: state}
}

func aMove(state string, calls ...MoveCall) TransferView {
	v := transfer("waiting")
	v.Send = &Send{State: state}
	v.Calls, v.Digest = calls, "d1"
	return v
}

func aMovePlan() MovePlan {
	return MovePlan{
		Plan: Plan{Coin: "USDT", Amount: decimal.NewFromInt(5), Possible: true, From: PlanEnd{AccountID: "a1", Name: "bybit main"},
			To: PlanEnd{AccountID: "a1", Name: "bybit main"}},
		Calls:  []MoveCall{aCall("planned")},
		Digest: "d1",
		Caps: &MoveCaps{Effective: TransferCaps{PerTransfer: decimal.NewFromInt(8), PerDay: decimal.NewFromInt(10),
			PerDestinationPerDay: decimal.NewFromInt(10), InTransit: decimal.NewFromInt(8)}},
	}
}

var moveArgs = []string{"wallets", "move", "-from", "a1:funding", "-to", "a1:trading", "-coin", "USDT", "-amount", "5"}

func TestAMoveIsShownAndSentOnlyOnAYes(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/moves/plan", http.StatusOK, aMovePlan())
	f.onData("POST /v1/moves", http.StatusOK, aMove(SendApproved, aCall("planned")))

	// No answer to the question sends nothing.
	r := f.run("n\n", moveArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, `5 USDT from bybit main funding to bybit main trading, with the transfer key "moves" of bybit main`,
		"Limits of USDT: 8 a move, 10 a day")
	if sent := f.askedFor(http.MethodPost, "/v1/moves"); len(sent) != 0 {
		t.Fatalf("sent without a yes: %+v", sent)
	}
	if asked := f.askedFor(http.MethodGet, "/v1/moves/plan"); asked[0].Path != "/v1/moves/plan?amount=5&coin=USDT&from=a1&from_wallet=funding&to=a1&to_wallet=trading" {
		t.Errorf("asked %+v", asked)
	}

	r = f.run("y\n", append(moveArgs, "-purpose", "margin")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Confirmed", "Gembo sends it: approved", "Follow it:", "transfers show t1")
	body := decodeBody(t, f.askedFor(http.MethodPost, "/v1/moves")[0])
	if body["digest"] != "d1" || body["from"] != "a1" || body["from_wallet"] != "funding" || body["to_wallet"] != "trading" ||
		body["amount"] != "5" || body["purpose"] != "margin" {
		t.Errorf("body %+v", body)
	}

	// -json alone shows the plan.
	r = f.run("", append([]string{"-json"}, moveArgs...)...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"digest": "d1"`)
	if sent := f.askedFor(http.MethodPost, "/v1/moves"); len(sent) != 1 {
		t.Errorf("-json without -yes sent: %+v", sent)
	}

	// One that cannot be sent is not asked about, whatever is answered.
	blocked := aMovePlan()
	blocked.Possible, blocked.Blockers = false, []string{"Add a transfer key."}
	f.onData("GET /v1/moves/plan", http.StatusOK, blocked)
	for _, args := range [][]string{append(moveArgs, "-yes"), append([]string{"-json"}, append(moveArgs, "-yes")...)} {
		wantCode(t, f.run("y\n", args...), 1)
	}
	if sent := f.askedFor(http.MethodPost, "/v1/moves"); len(sent) != 1 {
		t.Errorf("a blocked move was sent: %+v", sent)
	}

	for _, bad := range [][]string{
		{"wallets", "move", "-to", "a1", "-coin", "USDT", "-amount", "5"},
		{"wallets", "move", "-from", "a1", "-to", "a1", "-coin", "USDT", "-amount", "0"},
		append(moveArgs, "extra"),
		append(moveArgs, "-wait-timeout", "0"),
	} {
		wantCode(t, f.run("", bad...), 2)
	}
}

func TestAMoveIsWaitedFor(t *testing.T) {
	quickPoll(t)
	f := newFakeAPI(t)
	f.onData("GET /v1/moves/plan", http.StatusOK, aMovePlan())
	f.onData("POST /v1/moves", http.StatusOK, aMove(SendApproved, aCall("planned")))
	reads := 0
	f.on("GET /v1/transfers/t1", func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if reads < 3 {
			reply(w, http.StatusOK, aMove(SendSending, aCall(SendSubmitted)))
			return
		}
		done := aMove(SendDone, aCall("credited"))
		done.Status = "credited"
		reply(w, http.StatusOK, done)
	})
	r := f.run("", append(moveArgs, "-yes", "-wait")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "[credited]")

	// A call that is not known ends the wait: only the operator can say.
	f.onData("GET /v1/transfers/t1", http.StatusOK, aMove(SendSending, aCall(SendUnknown)))
	r = f.run("", append(moveArgs, "-yes", "-wait")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "is not known", "transfers resolve t1")

	stopped := aMove(SendStopped, aCall("failed"))
	stopped.Send.Reason = "venue_refused"
	f.onData("GET /v1/transfers/t1", http.StatusOK, stopped)
	r = f.run("", append(moveArgs, "-yes", "-wait")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "it stopped: venue refused")

	f.onData("GET /v1/transfers/t1", http.StatusOK, aMove(SendApproved, aCall("planned")))
	r = f.run("", append(moveArgs, "-yes", "-wait", "-wait-timeout", "20ms")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "still under way after 20ms")
}

func TestAStoppedMoveIsContinuedStoppedAndResolved(t *testing.T) {
	f := newFakeAPI(t)
	stopped := aMove(SendStopped, aCall("planned"))
	stopped.Send.Reason = "stopped_by_user"
	f.onData("GET /v1/transfers/t1", http.StatusOK, stopped)
	f.onData("POST /v1/moves/t1/continue", http.StatusOK, aMove(SendApproved, aCall("planned")))
	wantCode(t, f.run("n\n", "transfers", "continue", "t1"), 1)
	if sent := f.askedFor(http.MethodPost, "/v1/moves/t1/continue"); len(sent) != 0 {
		t.Fatalf("continued without a yes: %+v", sent)
	}
	r := f.run("y\n", "transfers", "continue", "t1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "stopped by user", "transfers continue t1", "Confirmed")
	if body := f.askedFor(http.MethodPost, "/v1/moves/t1/continue")[0].Body; body != `{"digest":"d1"}` {
		t.Errorf("body %s", body)
	}
	byHand := transfer("waiting")
	f.onData("GET /v1/transfers/t2", http.StatusOK, byHand)
	wantCode(t, f.run("", "transfers", "continue", "-yes", "t2"), 2)

	f.onData("POST /v1/moves/t1/stop", http.StatusOK, stopped)
	r = f.run("", "transfers", "stop", "t1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "nothing more of it is sent")

	f.onData("POST /v1/moves/t1/resolve", http.StatusOK, aMove(SendStopped, aCall("credited")))
	r = f.run("n\n", "transfers", "resolve", "t1", "-step", "1", "-not-sent")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "the money is moved twice")
	if sent := f.askedFor(http.MethodPost, "/v1/moves/t1/resolve"); len(sent) != 0 {
		t.Fatalf("resolved without a yes: %+v", sent)
	}
	wantCode(t, f.run("y\n", "transfers", "resolve", "t1", "-step", "1", "-sent"), 0)
	if body := f.askedFor(http.MethodPost, "/v1/moves/t1/resolve")[0].Body; body != `{"step":1,"sent":true}` {
		t.Errorf("body %s", body)
	}

	for _, bad := range [][]string{
		{"transfers", "resolve", "t1", "-sent"},
		{"transfers", "resolve", "t1", "-step", "1"},
		{"transfers", "resolve", "t1", "-step", "1", "-sent", "-not-sent"},
		{"transfers", "stop"},
		{"-json", "transfers", "resolve", "t1", "-step", "1", "-sent"},
	} {
		wantCode(t, f.run("", bad...), 2)
	}
}

func TestLimitsAndPause(t *testing.T) {
	f := newFakeAPI(t)
	eight := decimal.NewFromInt(8)
	limits := MoveLimits{CanMoveFunds: true, Sending: MoveSending{On: true, Mode: "live"}, Coins: []CoinLimit{{
		Coin:      "USDT",
		Limits:    &UserLimits{Coin: "USDT", PerTransfer: eight, PerDay: eight, PerDestinationPerDay: eight, InTransit: eight},
		Ceiling:   &TransferCaps{PerTransfer: eight, PerDay: eight, PerDestinationPerDay: eight, InTransit: eight},
		Effective: &TransferCaps{PerTransfer: eight, PerDay: eight, PerDestinationPerDay: eight, InTransit: eight},
		UsedToday: decimal.NewFromInt(3),
	}, {Coin: "BTC", Problem: "the platform has no ceiling for BTC"}}}
	f.onData("GET /v1/move-limits", http.StatusOK, limits)
	f.onData("PUT /v1/move-limits/{coin}", http.StatusOK, limits)
	f.onData("DELETE /v1/move-limits/{coin}", http.StatusOK, limits)
	r := f.run("", "wallets", "limits")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "The server sends moves", "8 / 8 / 8 / 8", "no ceiling for BTC")

	wantCode(t, f.run("", "wallets", "limits", "set", "-coin", "usdt", "-per-move", "8", "-per-day", "9", "-per-account-day", "10", "-in-transit", "11"), 0)
	put := f.askedFor(http.MethodPut, "/v1/move-limits/usdt")
	if body := decodeBody(t, put[0]); body["per_transfer"] != "8" || body["per_day"] != "9" || body["per_destination_per_day"] != "10" ||
		body["in_transit"] != "11" {
		t.Errorf("body %+v", body)
	}
	wantCode(t, f.run("", "wallets", "limits", "clear", "-coin", "USDT"), 0)
	if len(f.askedFor(http.MethodDelete, "/v1/move-limits/USDT")) != 1 {
		t.Errorf("asked %+v", f.asked())
	}
	for _, bad := range [][]string{
		{"wallets", "limits", "set", "-coin", "USDT", "-per-move", "8"},
		{"wallets", "limits", "clear"},
		{"wallets", "limits", "raise"},
		{"wallets", "pause", "now"},
	} {
		wantCode(t, f.run("", bad...), 2)
	}

	paused := limits
	paused.PausedAt, paused.Sending = &apiNow, MoveSending{Problem: "wallet-manager is not running"}
	f.onData("POST /v1/moves/pause", http.StatusOK, paused)
	f.onData("DELETE /v1/moves/pause", http.StatusOK, limits)
	r = f.run("", "wallets", "pause")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Paused", "Your moves are paused", "The server sends nothing: wallet-manager is not running")
	wantCode(t, f.run("", "wallets", "resume"), 0)
}

func TestTransferKeysAreAskedForAndNeverShown(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/account/venue-accounts", http.StatusOK, []VenueAccount{{ID: "a1", ExchangeID: "okx", Label: "desk"}})
	f.onData("POST /v1/account/transfer-keys", http.StatusOK, TransferKey{ID: "k1", AccountID: "a1", Title: "moves", APIKey: "********9999"})
	f.onData("DELETE /v1/account/transfer-keys/{id}", http.StatusOK, map[string]bool{"deleted": true})
	add := []string{"accounts", "transfer-keys", "add", "-account", "a1", "-title", "moves", "-secrets-stdin"}
	r := f.run("the-key-9999\nthe-secret\nthe-phrase\n", add...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Stored transfer key k1", "********9999")
	mustNotContain(t, "stdout", r.stdout+r.stderr, "the-key", "the-secret", "the-phrase")
	body := decodeBody(t, f.askedFor(http.MethodPost, "/v1/account/transfer-keys")[0])
	if body["account_id"] != "a1" || body["api_key"] != "the-key-9999" || body["api_secret"] != "the-secret" || body["passphrase"] != "the-phrase" {
		t.Errorf("body %+v", body)
	}

	// The secrets are not asked for when the account is not one, nor without a
	// terminal unless stdin is named.
	wantCode(t, f.run("k\ns\np\n", "accounts", "transfer-keys", "add", "-account", "zz", "-title", "moves", "-secrets-stdin"), 1)
	wantCode(t, f.run("", "accounts", "transfer-keys", "add", "-account", "a1", "-title", "moves"), 2)
	wantCode(t, f.run("", "accounts", "transfer-keys", "add", "-account", "a1", "-secrets-stdin"), 2)

	wantCode(t, f.run("n\n", "accounts", "transfer-keys", "remove", "k1"), 1)
	if len(f.askedFor(http.MethodDelete, "/v1/account/transfer-keys")) != 0 {
		t.Error("removed without a yes")
	}
	r = f.run("", "accounts", "transfer-keys", "remove", "-yes", "k1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Removed transfer key k1")
	wantCode(t, f.run("", "accounts", "transfer-keys", "show"), 2)
}
