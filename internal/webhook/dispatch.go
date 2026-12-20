package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bethmaloney/mailgun-mock-api/internal/mock"
	ws "github.com/bethmaloney/mailgun-mock-api/internal/websocket"
	"gorm.io/gorm"
)

// RealisticRetrySchedule is Mailgun's documented wait before each retry of a
// webhook POST that did not get a 200 or 406 response (about 8 hours total).
var RealisticRetrySchedule = []time.Duration{
	5 * time.Minute, 10 * time.Minute, 15 * time.Minute,
	1 * time.Hour, 2 * time.Hour, 4 * time.Hour,
}

// maxStoredResponseBody caps how much of a webhook response body is recorded.
const maxStoredResponseBody = 4096

// Dispatcher POSTs signed webhook payloads to the URLs subscribed to an
// event, records every attempt as a WebhookDelivery, and retries failures
// according to the mock's webhook_delivery config.
type Dispatcher struct {
	db     *gorm.DB
	config *mock.MockConfig
	client *http.Client
	hub    *ws.Hub

	// mu guards ctx and cancel. Starting a dispatch and recording a delivery
	// hold the read lock, so Reset waits for both, and neither can mix the
	// state from before a reset with the state after it.
	mu     sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewDispatcher creates a Dispatcher that reads webhook URLs from db and
// signs payloads with config's HTTP signing key.
func NewDispatcher(db *gorm.DB, config *mock.MockConfig) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	client := &http.Client{
		// Mailgun counts only 200 and 406 as final, so a redirect is recorded
		// and retried like any other status instead of being followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Dispatcher{db: db, config: config, client: client, ctx: ctx, cancel: cancel}
}

// SetHub sets the WebSocket hub told about each recorded delivery attempt,
// so the dashboard can refresh when a background delivery finishes.
func (d *Dispatcher) SetHub(hub *ws.Hub) {
	d.hub = hub
}

// Reset stops every in-flight delivery and pending retry, then runs clearData
// (the mock's /mock/reset data clearing) before any new dispatch can start, so
// no dispatch pairs the new context with webhook URLs clearData is about to delete.
func (d *Dispatcher) Reset(clearData func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancel()
	d.ctx, d.cancel = context.WithCancel(context.Background())
	return clearData()
}

// Wait blocks until every delivery started so far, including retries, has
// finished. Tests use it in immediate retry mode.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// MatchingURLs returns the domain-level and account-level webhook URLs
// subscribed to webhookName for domainName, deduplicated so each URL is
// called once, as Mailgun does.
func (d *Dispatcher) MatchingURLs(domainName, webhookName string) []string {
	var urls []string
	seen := map[string]bool{}
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}

	var domainWebhooks []DomainWebhook
	d.db.Where("domain_name = ? AND event_type = ?", domainName, webhookName).Order("url").Find(&domainWebhooks)
	for _, dw := range domainWebhooks {
		add(dw.URL)
	}

	var accountWebhooks []AccountWebhook
	d.db.Order("created_at").Find(&accountWebhooks)
	for _, aw := range accountWebhooks {
		var eventTypes []string
		if err := json.Unmarshal([]byte(aw.EventTypes), &eventTypes); err != nil {
			continue
		}
		for _, et := range eventTypes {
			if et == webhookName {
				add(aw.URL)
				break
			}
		}
	}
	return urls
}

// Sign returns the Mailgun webhook signature object: a timestamp, a random
// 50-character token, and the hex HMAC-SHA256 of timestamp+token keyed with
// the signing key.
func Sign(signingKey string, now time.Time) map[string]interface{} {
	timestamp := strconv.FormatInt(now.Unix(), 10)
	token := generateRandomHex(25)
	mac := hmac.New(sha256.New, []byte(signingKey))
	mac.Write([]byte(timestamp + token))
	return map[string]interface{}{
		"timestamp": timestamp,
		"token":     token,
		"signature": hex.EncodeToString(mac.Sum(nil)),
	}
}

// AttemptResult is the outcome of the first POST to one webhook URL.
type AttemptResult struct {
	URL        string `json:"url"`
	StatusCode int    `json:"status_code"` // 0 when there was no response
	Error      string `json:"error,omitempty"`
}

// Dispatch sends eventData to every URL subscribed to webhookName on
// domainName and returns how many URLs it is sending to. Delivery happens in
// the background, like Mailgun's, so the caller does not wait for the
// receiving server.
func (d *Dispatcher) Dispatch(domainName, webhookName, messageID string, eventData map[string]interface{}) int {
	return len(d.dispatch(domainName, webhookName, messageID, eventData, false))
}

// DispatchAndWait is Dispatch for the mock's trigger endpoints: it waits for
// the first POST to each URL and returns the results, so a test knows its
// webhook has arrived when the trigger returns. Retries still run in the
// background.
func (d *Dispatcher) DispatchAndWait(domainName, webhookName, messageID string, eventData map[string]interface{}) []AttemptResult {
	return d.dispatch(domainName, webhookName, messageID, eventData, true)
}

func (d *Dispatcher) dispatch(domainName, webhookName, messageID string, eventData map[string]interface{}, wait bool) []AttemptResult {
	if d == nil {
		return []AttemptResult{}
	}
	// Take the context and the URLs under one read lock, so a reset either
	// cancels this dispatch or runs before it reads the URLs.
	d.mu.RLock()
	ctx := d.ctx
	urls := d.MatchingURLs(domainName, webhookName)
	d.mu.RUnlock()
	results := make([]AttemptResult, len(urls))

	eventID, _ := eventData["id"].(string)

	var first sync.WaitGroup
	for i, u := range urls {
		results[i].URL = u
		d.wg.Add(1)
		first.Add(1)
		go func(i int, url string) {
			defer d.wg.Done()
			d.deliver(ctx, url, domainName, webhookName, messageID, eventID, eventData, func(r AttemptResult) {
				results[i] = r
				first.Done()
			})
		}(i, u)
	}
	if wait {
		first.Wait()
	}
	return results
}

// deliver POSTs to one URL, retrying until it gets 200 or 406 or runs out of
// attempts. Mailgun does not retry delivered webhooks.
// onFirst is called with the result of the first attempt.
func (d *Dispatcher) deliver(ctx context.Context, url, domainName, webhookName, messageID, eventID string, eventData map[string]interface{}, onFirst func(AttemptResult)) {
	maxAttempts := 1 + len(RealisticRetrySchedule)
	if webhookName == "delivered" {
		maxAttempts = 1
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			if attempt == 1 {
				onFirst(AttemptResult{URL: url, Error: ctx.Err().Error()})
			}
			return
		}
		result := d.attempt(ctx, url, domainName, webhookName, messageID, eventID, eventData, attempt)
		if attempt == 1 {
			onFirst(result)
		}
		status := result.StatusCode
		if status == http.StatusOK || status == http.StatusNotAcceptable || attempt == maxAttempts {
			return
		}

		var wait time.Duration
		if mock.Snapshot(d.config).WebhookDelivery.WebhookRetryMode == "realistic" {
			wait = RealisticRetrySchedule[attempt-1]
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// attempt makes one signed POST and records it.
func (d *Dispatcher) attempt(ctx context.Context, url, domainName, webhookName, messageID, eventID string, eventData map[string]interface{}, attempt int) AttemptResult {
	cfg := mock.Snapshot(d.config)
	body, _ := json.Marshal(map[string]interface{}{
		"signature":  Sign(cfg.Authentication.SigningKey, time.Now()),
		"event-data": eventData,
	})

	timeout := time.Duration(cfg.WebhookDelivery.WebhookTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	delivery := WebhookDelivery{
		WebhookURL: url,
		EventType:  webhookName,
		EventID:    eventID,
		MessageID:  messageID,
		DomainName: domainName,
		Attempt:    attempt,
		Payload:    string(body),
	}

	start := time.Now()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "mailgun-mock-api/webhooks")
		var resp *http.Response
		resp, err = d.client.Do(req)
		if err == nil {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxStoredResponseBody))
			resp.Body.Close()
			delivery.StatusCode = resp.StatusCode
			delivery.ResponseBody = string(respBody)
		}
	}
	delivery.ResponseTimeMs = int(time.Since(start).Milliseconds())
	if err != nil {
		delivery.Error = err.Error()
	}

	// A reset may have cleared the tables while this request was in flight;
	// don't write a row that belongs to the old data.
	d.mu.RLock()
	recorded := ctx.Err() == nil && d.db.Create(&delivery).Error == nil
	d.mu.RUnlock()
	if recorded && d.hub != nil {
		d.hub.Broadcast <- ws.BroadcastMessage{
			Type: "webhook.delivery",
			Data: map[string]interface{}{"id": delivery.ID, "url": url, "event_type": webhookName, "attempt": attempt},
		}
	}
	return AttemptResult{URL: url, StatusCode: delivery.StatusCode, Error: delivery.Error}
}
