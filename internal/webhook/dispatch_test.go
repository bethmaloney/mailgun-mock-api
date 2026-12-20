package webhook_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bethmaloney/mailgun-mock-api/internal/mock"
	ws "github.com/bethmaloney/mailgun-mock-api/internal/websocket"
)

// ---------------------------------------------------------------------------
// Webhook receiver helper
// ---------------------------------------------------------------------------

// receivedWebhook is one POST captured by a webhookReceiver.
type receivedWebhook struct {
	Path        string
	ContentType string
	Body        map[string]interface{}
}

// webhookReceiver is a local HTTP server that records webhook POSTs and
// answers with the next status from its script (the last status repeats).
type webhookReceiver struct {
	*httptest.Server
	mu       sync.Mutex
	received []receivedWebhook
	statuses []int
}

func newWebhookReceiver(t *testing.T, statuses ...int) *webhookReceiver {
	t.Helper()
	if len(statuses) == 0 {
		statuses = []int{http.StatusOK}
	}
	wr := &webhookReceiver{statuses: statuses}
	wr.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)

		wr.mu.Lock()
		wr.received = append(wr.received, receivedWebhook{Path: r.URL.Path, ContentType: r.Header.Get("Content-Type"), Body: body})
		n := len(wr.received)
		wr.mu.Unlock()

		status := wr.statuses[len(wr.statuses)-1]
		if n <= len(wr.statuses) {
			status = wr.statuses[n-1]
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, "status %d", status)
	}))
	t.Cleanup(wr.Close)
	return wr
}

// byPath returns the captured POSTs sent to path.
func (wr *webhookReceiver) byPath(path string) []receivedWebhook {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	var out []receivedWebhook
	for _, rw := range wr.received {
		if rw.Path == path {
			out = append(out, rw)
		}
	}
	return out
}

// eventData returns the event-data object of a captured webhook.
func eventData(t *testing.T, rw receivedWebhook) map[string]interface{} {
	t.Helper()
	ed, ok := rw.Body["event-data"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected event-data object, got %v", rw.Body)
	}
	return ed
}

// listDeliveries returns the delivery log items, newest first.
func listDeliveries(t *testing.T, router http.Handler) []map[string]interface{} {
	t.Helper()
	rec := doRequest(t, router, "GET", "/mock/webhooks/deliveries?limit=100", nil)
	assertStatus(t, rec, http.StatusOK)
	var body struct {
		Items []map[string]interface{} `json:"items"`
	}
	decodeJSON(t, rec, &body)
	return body.Items
}

// sendDeliveryTestMessage sends a message with a display-name recipient and
// a custom variable, and returns the Message-Id from the response.
func sendDeliveryTestMessage(t *testing.T, router http.Handler) string {
	t.Helper()
	rec := doRequestMultiValue(t, router, "POST", fmt.Sprintf("/v3/%s/messages", testDomain), []fieldPair{
		{key: "from", value: "Loans <loans@" + testDomain + ">"},
		{key: "to", value: `"Priya Nair" <ruth@example.test>`},
		{key: "subject", value: "Your application"},
		{key: "text", value: "Hello"},
		{key: "v:application_id", value: "APP-42"},
	})
	assertStatus(t, rec, http.StatusOK)
	var body map[string]interface{}
	decodeJSON(t, rec, &body)
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("expected message id in send response, got %v", body)
	}
	return id
}

// ---------------------------------------------------------------------------
// Delivery tests
// ---------------------------------------------------------------------------

// Sending a message POSTs signed JSON for each event to every subscribed
// domain-level and account-level URL, once per URL.
func TestDispatch_SendsSignedEventsToDomainAndAccountURLs(t *testing.T) {
	router, _, wd, cfg := setupDelivery(t)
	recv := newWebhookReceiver(t)

	// /shared is registered for delivered at both levels and must be called
	// once per event; /account-only only hears accepted.
	rec := doRequestMultiValue(t, router, "POST", fmt.Sprintf("/v3/domains/%s/webhooks", testDomain), []fieldPair{
		{key: "id", value: "delivered"},
		{key: "url", value: recv.URL + "/shared"},
	})
	assertStatus(t, rec, http.StatusOK)
	createAccountWebhook(t, router, recv.URL+"/shared", []string{"delivered", "accepted"}, "")
	createAccountWebhook(t, router, recv.URL+"/account-only", []string{"accepted"}, "")

	sendDeliveryTestMessage(t, router)
	wd.Wait()

	shared := recv.byPath("/shared")
	if len(shared) != 2 {
		t.Fatalf("expected /shared to get accepted and delivered once each (2 POSTs), got %d", len(shared))
	}
	events := map[string]bool{}
	for _, rw := range shared {
		events[eventData(t, rw)["event"].(string)] = true
	}
	if !events["accepted"] || !events["delivered"] {
		t.Errorf("expected accepted and delivered at /shared, got %v", events)
	}
	if got := recv.byPath("/account-only"); len(got) != 1 || eventData(t, got[0])["event"] != "accepted" {
		t.Fatalf("expected one accepted POST at /account-only, got %v", got)
	}

	rw := shared[0]
	if rw.ContentType != "application/json" {
		t.Errorf("expected Content-Type application/json, got %q", rw.ContentType)
	}

	// Signature: HMAC-SHA256 of timestamp+token under the signing key.
	sig, ok := rw.Body["signature"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected signature object, got %v", rw.Body)
	}
	timestamp, _ := sig["timestamp"].(string)
	token, _ := sig["token"].(string)
	if len(token) != 50 {
		t.Errorf("expected 50-character token, got %q", token)
	}
	if ts, err := strconv.ParseInt(timestamp, 10, 64); err != nil || time.Since(time.Unix(ts, 0)) > time.Minute {
		t.Errorf("expected a current Unix timestamp string, got %q", timestamp)
	}
	mac := hmac.New(sha256.New, []byte(cfg.Authentication.SigningKey))
	mac.Write([]byte(timestamp + token))
	if want := hex.EncodeToString(mac.Sum(nil)); sig["signature"] != want {
		t.Errorf("signature does not verify: got %v, want %s", sig["signature"], want)
	}

	ed := eventData(t, rw)
	if ed["recipient"] != "ruth@example.test" {
		t.Errorf("expected bare recipient, got %v", ed["recipient"])
	}
	if uv, _ := ed["user-variables"].(map[string]interface{}); uv["application_id"] != "APP-42" {
		t.Errorf("expected user-variables.application_id=APP-42, got %v", ed["user-variables"])
	}
	if d, _ := ed["domain"].(map[string]interface{}); d["name"] != testDomain {
		t.Errorf("expected domain.name=%q, got %v", testDomain, ed["domain"])
	}
	if a, _ := ed["account"].(map[string]interface{}); a["id"] != mock.AccountID {
		t.Errorf("expected account.id=%q, got %v", mock.AccountID, ed["account"])
	}
	if id, _ := ed["id"].(string); len(id) != 22 {
		t.Errorf("expected 22-character event id, got %q", id)
	}

	// Every POST is in the delivery log with its real status.
	deliveries := listDeliveries(t, router)
	if len(deliveries) != 3 {
		t.Fatalf("expected 3 delivery records, got %d", len(deliveries))
	}
	for _, d := range deliveries {
		resp, _ := d["response"].(map[string]interface{})
		if resp["status_code"] != float64(200) || d["success"] != true {
			t.Errorf("expected recorded status 200 and success, got %v", d)
		}
		if d["message_id"] == "" {
			t.Errorf("expected message_id on delivery, got %v", d)
		}
	}
}

// A webhook answering 500 is retried until it answers 200, and every attempt
// is recorded with the status it got.
func TestDispatch_RetriesUntil200(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	recv := newWebhookReceiver(t, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusOK)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"permanent_fail"}, "")

	messageID := sendDeliveryTestMessage(t, router)
	rec := doAccountJSON(t, router, "POST", "/mock/webhooks/trigger", map[string]interface{}{
		"domain": testDomain, "event_type": "permanent_fail", "message_id": messageID,
	})
	assertStatus(t, rec, http.StatusOK)
	wd.Wait()

	if got := len(recv.byPath("/hook")); got != 3 {
		t.Fatalf("expected 3 POSTs (500, 503, 200), got %d", got)
	}
	deliveries := listDeliveries(t, router)
	if len(deliveries) != 3 {
		t.Fatalf("expected 3 delivery records, got %d", len(deliveries))
	}
	byAttempt := map[float64]map[string]interface{}{}
	for _, d := range deliveries {
		byAttempt[d["attempt"].(float64)] = d
	}
	for attempt, want := range map[float64]float64{1: 500, 2: 503, 3: 200} {
		d := byAttempt[attempt]
		resp, _ := d["response"].(map[string]interface{})
		if resp["status_code"] != want {
			t.Errorf("attempt %v: expected status %v, got %v", attempt, want, resp["status_code"])
		}
		if (want == 200) != (d["success"] == true) {
			t.Errorf("attempt %v: expected success=%v, got %v", attempt, want == 200, d["success"])
		}
		if d["event_type"] != "permanent_fail" {
			t.Errorf("attempt %v: expected event_type permanent_fail, got %v", attempt, d["event_type"])
		}
	}
}

// 406 tells Mailgun to stop; a 2xx other than 200 is not success and is retried.
func TestDispatch_406StopsRetriesBut204DoesNot(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	rejecting := newWebhookReceiver(t, http.StatusNotAcceptable)
	noContent := newWebhookReceiver(t, http.StatusNoContent, http.StatusOK)
	createAccountWebhook(t, router, rejecting.URL+"/hook", []string{"opened"}, "")
	createAccountWebhook(t, router, noContent.URL+"/hook", []string{"opened"}, "")

	messageID := sendDeliveryTestMessage(t, router)
	rec := doAccountJSON(t, router, "POST", "/mock/webhooks/trigger", map[string]interface{}{
		"domain": testDomain, "event_type": "opened", "message_id": messageID,
	})
	assertStatus(t, rec, http.StatusOK)
	wd.Wait()

	if got := len(rejecting.byPath("/hook")); got != 1 {
		t.Errorf("expected 1 POST to the 406 receiver, got %d", got)
	}
	if got := len(noContent.byPath("/hook")); got != 2 {
		t.Errorf("expected the 204 to be retried once (2 POSTs), got %d", got)
	}
}

// Mailgun does not retry delivered webhooks.
func TestDispatch_DeliveredIsNotRetried(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	recv := newWebhookReceiver(t, http.StatusInternalServerError)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"delivered"}, "")

	sendDeliveryTestMessage(t, router)
	wd.Wait()

	if got := len(recv.byPath("/hook")); got != 1 {
		t.Errorf("expected exactly 1 POST for a failing delivered webhook, got %d", got)
	}
}

// A redirect is not followed: Mailgun counts only 200 and 406 as final, so
// the 302 is recorded and retried, and the redirect target is never called.
func TestDispatch_RedirectIsRecordedAndRetried(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	var mu sync.Mutex
	hits := map[string]int{}
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		first := r.URL.Path == "/hook" && hits["/hook"] == 1
		mu.Unlock()
		if first {
			http.Redirect(w, r, "/moved", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer recv.Close()
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"accepted"}, "")

	sendDeliveryTestMessage(t, router)
	wd.Wait()

	mu.Lock()
	defer mu.Unlock()
	if hits["/hook"] != 2 || hits["/moved"] != 0 {
		t.Fatalf("expected 2 POSTs to /hook and none to /moved, got %v", hits)
	}
	statuses := map[float64]interface{}{}
	for _, d := range listDeliveries(t, router) {
		resp, _ := d["response"].(map[string]interface{})
		statuses[d["attempt"].(float64)] = resp["status_code"]
	}
	if statuses[1] != float64(302) || statuses[2] != float64(200) {
		t.Errorf("expected attempts 1=302 and 2=200, got %v", statuses)
	}
}

// Each recorded attempt notifies the dashboard, including background retries
// that finish after the send request has returned.
func TestDispatch_NotifiesDashboardOfEachAttempt(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	hub := ws.NewHub()
	wd.SetHub(hub)
	attempts := make(chan float64, 10)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case msg := <-hub.Broadcast:
				if data, ok := msg.Data.(map[string]interface{}); ok && msg.Type == "webhook.delivery" {
					attempts <- float64(data["attempt"].(int))
				}
			case <-stop:
				return
			}
		}
	}()
	recv := newWebhookReceiver(t, http.StatusInternalServerError, http.StatusOK)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"accepted"}, "")

	sendDeliveryTestMessage(t, router)
	wd.Wait()

	for _, want := range []float64{1, 2} {
		select {
		case got := <-attempts:
			if got != want {
				t.Errorf("expected a notification for attempt %v, got %v", want, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no webhook.delivery notification for attempt %v", want)
		}
	}
}

// A URL with nothing listening is recorded as a failure with no status code
// and retried the full number of times.
func TestDispatch_UnreachableURLIsRecordedAsFailure(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/hook"
	dead.Close()
	createAccountWebhook(t, router, deadURL, []string{"accepted"}, "")

	sendDeliveryTestMessage(t, router)
	wd.Wait()

	deliveries := listDeliveries(t, router)
	if len(deliveries) != 7 {
		t.Fatalf("expected 7 attempts (1 + 6 retries), got %d", len(deliveries))
	}
	for _, d := range deliveries {
		resp, _ := d["response"].(map[string]interface{})
		if resp["status_code"] != float64(0) || d["success"] != false {
			t.Errorf("expected status 0 and success=false, got %v", d)
		}
		if e, _ := d["error"].(string); e == "" {
			t.Errorf("expected a transport error to be recorded, got %v", d)
		}
	}
}

// In realistic mode the first retry waits Mailgun's 5 minutes, and a reset
// cancels it.
func TestDispatch_RealisticModeWaitsAndResetCancels(t *testing.T) {
	router, _, wd, cfg := setupDelivery(t)
	cfg.WebhookDelivery.WebhookRetryMode = "realistic"
	recv := newWebhookReceiver(t, http.StatusInternalServerError)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"accepted"}, "")

	sendDeliveryTestMessage(t, router)

	deadline := time.Now().Add(5 * time.Second)
	for len(recv.byPath("/hook")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if got := len(recv.byPath("/hook")); got != 1 {
		t.Fatalf("expected only the first attempt before the 5 minute wait, got %d", got)
	}

	done := make(chan struct{})
	go func() { wd.Wait(); close(done) }()
	if err := wd.Reset(func() error { return nil }); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pending retry was not cancelled")
	}
}

// A dispatch that starts while a reset is clearing data waits for it, so it
// sees the cleared subscriptions instead of posting to the old URLs with the
// post-reset context.
func TestDispatch_DuringResetDoesNotUseOldURLs(t *testing.T) {
	router, db, wd, _ := setupDelivery(t)
	recv := newWebhookReceiver(t)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"accepted"}, "")

	dispatched := make(chan int)
	err := wd.Reset(func() error {
		go func() { dispatched <- wd.Dispatch(testDomain, "accepted", "", map[string]interface{}{"id": "evt"}) }()
		time.Sleep(100 * time.Millisecond) // let an unguarded dispatch read the URLs
		return db.Exec("DELETE FROM account_webhooks").Error
	})
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if n := <-dispatched; n != 0 {
		t.Errorf("expected the dispatch to find no URLs after the reset, got %d", n)
	}
	wd.Wait()
	if got := len(recv.byPath("/hook")); got != 0 {
		t.Errorf("expected no POSTs to a URL deleted by the reset, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// /mock/webhooks/trigger and /mock/events triggers
// ---------------------------------------------------------------------------

// The trigger finds the message by its Message-Id with or without angle
// brackets and sends the same payload as a stored failed event.
func TestTriggerWebhook_PermanentFailPayload(t *testing.T) {
	router, _, wd, _ := setupDelivery(t)
	recv := newWebhookReceiver(t)
	rec := doRequestMultiValue(t, router, "POST", fmt.Sprintf("/v3/domains/%s/webhooks", testDomain), []fieldPair{
		{key: "id", value: "permanent_fail"},
		{key: "url", value: recv.URL + "/hook"},
	})
	assertStatus(t, rec, http.StatusOK)

	messageID := sendDeliveryTestMessage(t, router)
	for _, id := range []string{messageID, strings.Trim(messageID, "<>")} {
		rec := doAccountJSON(t, router, "POST", "/mock/webhooks/trigger", map[string]interface{}{
			"domain": testDomain, "event_type": "permanent_fail", "message_id": id,
		})
		assertStatus(t, rec, http.StatusOK)
		var body map[string]interface{}
		decodeJSON(t, rec, &body)
		if body["deliveries"] != float64(1) {
			t.Errorf("message_id %q: expected 1 delivery, got %v", id, body["deliveries"])
		}
	}
	wd.Wait()

	got := recv.byPath("/hook")
	if len(got) != 2 {
		t.Fatalf("expected 2 POSTs, got %d", len(got))
	}
	ed := eventData(t, got[0])
	checks := map[string]interface{}{
		"event":            "failed",
		"severity":         "permanent",
		"reason":           "bounce",
		"log-level":        "error",
		"recipient":        "ruth@example.test",
		"recipient-domain": "example.test",
	}
	for k, want := range checks {
		if ed[k] != want {
			t.Errorf("expected %s=%v, got %v", k, want, ed[k])
		}
	}
	if ds, _ := ed["delivery-status"].(map[string]interface{}); ds["code"] != float64(550) {
		t.Errorf("expected delivery-status.code 550, got %v", ed["delivery-status"])
	}
	if uv, _ := ed["user-variables"].(map[string]interface{}); uv["application_id"] != "APP-42" {
		t.Errorf("expected user-variables from the message, got %v", ed["user-variables"])
	}
	msg, _ := ed["message"].(map[string]interface{})
	headers, _ := msg["headers"].(map[string]interface{})
	wantHeaders := map[string]interface{}{
		"from":       "Loans <loans@" + testDomain + ">",
		"to":         `"Priya Nair" <ruth@example.test>`,
		"subject":    "Your application",
		"message-id": messageID,
	}
	for k, want := range wantHeaders {
		if headers[k] != want {
			t.Errorf("expected message.headers.%s=%v, got %v", k, want, headers[k])
		}
	}
}

// Without a message_id the trigger sends a sample message's payload, and it
// answers only after the first POST, with each URL's status.
func TestTriggerWebhook_WithoutMessageWaitsForFirstAttempt(t *testing.T) {
	router, _, _, _ := setupDelivery(t)
	recv := newWebhookReceiver(t, http.StatusServiceUnavailable, http.StatusOK)
	createAccountWebhook(t, router, recv.URL+"/hook", []string{"complained"}, "")

	rec := doAccountJSON(t, router, "POST", "/mock/webhooks/trigger", map[string]interface{}{
		"domain": testDomain, "event_type": "complained", "recipient": `"Ann" <ann@example.test>`,
	})
	assertStatus(t, rec, http.StatusOK)
	var body struct {
		Deliveries int `json:"deliveries"`
		Results    []struct {
			URL        string `json:"url"`
			StatusCode int    `json:"status_code"`
		} `json:"results"`
	}
	decodeJSON(t, rec, &body)
	if body.Deliveries != 1 || len(body.Results) != 1 || body.Results[0].StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected one result with the first attempt's 503, got %+v", body)
	}

	got := recv.byPath("/hook")
	if len(got) == 0 {
		t.Fatal("expected the webhook to have arrived before the trigger returned")
	}
	ed := eventData(t, got[0])
	if ed["event"] != "complained" || ed["recipient"] != "ann@example.test" {
		t.Errorf("expected complained for ann@example.test, got event=%v recipient=%v", ed["event"], ed["recipient"])
	}
}

func TestTriggerWebhook_Errors(t *testing.T) {
	router, _, _, _ := setupDelivery(t)
	messageID := sendDeliveryTestMessage(t, router)

	cases := []struct {
		name string
		body map[string]interface{}
		want int
	}{
		{"unknown event type", map[string]interface{}{"domain": testDomain, "event_type": "bounced", "message_id": messageID}, http.StatusBadRequest},
		{"unknown message", map[string]interface{}{"domain": testDomain, "event_type": "delivered", "message_id": "<nope@" + testDomain + ">"}, http.StatusNotFound},
		{"unknown domain", map[string]interface{}{"domain": "nope.example.com", "event_type": "delivered", "message_id": messageID}, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAccountJSON(t, router, "POST", "/mock/webhooks/trigger", tc.body)
			assertStatus(t, rec, tc.want)
		})
	}
}

// The /mock/events triggers store the event and send it to the webhook its
// name maps to: a temporary failure goes to temporary_fail as event "failed"
// with severity "temporary".
func TestMockEventTriggers_SendWebhooks(t *testing.T) {
	router, _, _, _ := setupDelivery(t)
	recv := newWebhookReceiver(t)
	createAccountWebhook(t, router, recv.URL+"/temporary", []string{"temporary_fail"}, "")
	createAccountWebhook(t, router, recv.URL+"/permanent", []string{"permanent_fail"}, "")
	createAccountWebhook(t, router, recv.URL+"/clicked", []string{"clicked"}, "")

	storageKey := strings.Trim(sendDeliveryTestMessage(t, router), "<>")

	rec := doAccountJSON(t, router, "POST", fmt.Sprintf("/mock/events/%s/fail/%s", testDomain, storageKey), map[string]string{"severity": "temporary"})
	assertStatus(t, rec, http.StatusOK)
	var triggered map[string]interface{}
	decodeJSON(t, rec, &triggered)
	rec = doAccountJSON(t, router, "POST", fmt.Sprintf("/mock/events/%s/click/%s", testDomain, storageKey), map[string]string{"url": "https://example.test/apply"})
	assertStatus(t, rec, http.StatusOK)
	// No wd.Wait(): the triggers return only after the first POST, so the
	// webhooks have already arrived.

	if got := recv.byPath("/permanent"); len(got) != 0 {
		t.Errorf("expected no permanent_fail POSTs, got %d", len(got))
	}
	temp := recv.byPath("/temporary")
	if len(temp) != 1 {
		t.Fatalf("expected 1 temporary_fail POST, got %d", len(temp))
	}
	ed := eventData(t, temp[0])
	if ed["event"] != "failed" || ed["severity"] != "temporary" || ed["recipient"] != "ruth@example.test" {
		t.Errorf("expected failed/temporary for ruth@example.test, got event=%v severity=%v recipient=%v", ed["event"], ed["severity"], ed["recipient"])
	}
	if ed["id"] != triggered["event_id"] {
		t.Errorf("expected webhook event id %v to match the stored event %v", ed["id"], triggered["event_id"])
	}
	clicked := recv.byPath("/clicked")
	if len(clicked) != 1 || eventData(t, clicked[0])["url"] != "https://example.test/apply" {
		t.Errorf("expected one clicked POST with the url, got %v", clicked)
	}
}
