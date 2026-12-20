package event

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bethmaloney/mailgun-mock-api/internal/database"
	"github.com/bethmaloney/mailgun-mock-api/internal/response"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm/clause"
)

// ---------------------------------------------------------------------------
// Message lookup helper (avoids importing message package)
// ---------------------------------------------------------------------------

type messageLookup struct {
	StorageKey      string
	DomainName      string
	MessageID       string
	From            string
	To              string
	Subject         string
	Tags            string
	CustomVariables string
}

func (messageLookup) TableName() string { return "stored_messages" }

// allowlistLookup is a minimal struct for querying the allowlist_entries table
type allowlistLookup struct {
	database.BaseModel
	DomainName string
	Type       string
	Value      string
}

func (allowlistLookup) TableName() string { return "allowlist_entries" }

// isAllowlisted checks if a recipient address or its domain is on the allowlist.
func (h *Handlers) isAllowlisted(domainName, recipientAddress string) bool {
	// Check if the exact address is on the allowlist
	var addrEntry allowlistLookup
	if err := h.db.Where("domain_name = ? AND type = ? AND value = ?", domainName, "address", recipientAddress).First(&addrEntry).Error; err == nil {
		return true
	}

	// Check if the recipient's domain is on the allowlist
	recipientDomain := extractDomain(recipientAddress)
	if recipientDomain != "" {
		var domEntry allowlistLookup
		if err := h.db.Where("domain_name = ? AND type = ? AND value = ?", domainName, "domain", recipientDomain).First(&domEntry).Error; err == nil {
			return true
		}
	}

	return false
}

// ---------------------------------------------------------------------------
// Shared trigger helpers
// ---------------------------------------------------------------------------

// findMessage looks up a stored message on domainName by its storage key or
// its Message-Id, with or without angle brackets. The storage key is the
// Message-Id without brackets, so all three forms find the same message.
func (h *Handlers) findMessage(domainName, id string) (messageLookup, bool) {
	key := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(id), "<"), ">")
	var msg messageLookup
	if key == "" {
		return msg, false
	}
	err := h.db.Where("domain_name = ? AND storage_key = ?", domainName, key).First(&msg).Error
	return msg, err == nil
}

// triggerLookup extracts URL params, verifies the domain exists, and looks up
// the stored message. It returns the domain name and message lookup on success,
// or writes an error response and returns false.
func (h *Handlers) triggerLookup(w http.ResponseWriter, r *http.Request) (string, messageLookup, bool) {
	domainName := chi.URLParam(r, "domain")
	messageID := chi.URLParam(r, "message_id")

	// Verify domain exists
	var dl domainLookup
	if err := h.db.Where("name = ?", domainName).First(&dl).Error; err != nil {
		response.RespondError(w, http.StatusNotFound, "Domain not found")
		return "", messageLookup{}, false
	}

	msg, ok := h.findMessage(domainName, messageID)
	if !ok {
		response.RespondError(w, http.StatusNotFound, "Message not found")
		return "", messageLookup{}, false
	}

	return domainName, msg, true
}

// triggerRequest is the optional JSON body of the mock event triggers.
type triggerRequest struct {
	Recipient string `json:"recipient"` // which recipient; defaults to the first one
	Severity  string `json:"severity"`  // fail only: "permanent" (default) or "temporary"
	Reason    string `json:"reason"`    // fail only
	URL       string `json:"url"`       // click only
}

// parseTriggerRequest decodes the optional trigger body. An empty or invalid
// body leaves every field at its default.
func parseTriggerRequest(r *http.Request) triggerRequest {
	var req triggerRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	return req
}

// triggerRecipient returns the bare address the trigger applies to: the one
// requested, or the message's first recipient.
func triggerRecipient(msg messageLookup, requested string) string {
	if requested != "" {
		return BareAddress(requested)
	}
	if recipients := ParseRecipients(msg.To); len(recipients) > 0 {
		return recipients[0]
	}
	return ""
}

// messageInfo converts a stored message lookup into the fields events copy.
func (msg messageLookup) info(domainName string) MessageInfo {
	return MessageInfo{
		DomainName:    domainName,
		MessageID:     msg.MessageID,
		StorageKey:    msg.StorageKey,
		From:          msg.From,
		To:            msg.To,
		Subject:       msg.Subject,
		Tags:          msg.Tags,
		UserVariables: msg.CustomVariables,
	}
}

// buildMinimalPayload builds a payload with only the message-id header in the
// message field (used for open, click, unsubscribe).
func buildMinimalPayload(ev Event, domainName string) map[string]interface{} {
	// Start with the standard payload
	payload := buildEventPayload(ev, domainName)
	// Replace the full message with a minimal one (only message-id header)
	payload["message"] = map[string]interface{}{
		"headers": map[string]interface{}{
			"message-id": ev.MessageID,
		},
	}
	return payload
}

// addClientInfoAndGeo adds ip, client-info, and geolocation fields to a payload.
func addClientInfoAndGeo(payload map[string]interface{}) {
	payload["ip"] = "127.0.0.1"
	payload["client-info"] = map[string]interface{}{
		"client-type": "browser",
		"client-os":   "Linux",
		"client-name": "Chrome",
		"device-type": "desktop",
		"user-agent":  "Mozilla/5.0 (mock)",
	}
	payload["geolocation"] = map[string]interface{}{
		"country": "US",
		"region":  "CA",
		"city":    "San Francisco",
	}
}

// buildTriggeredEvent builds the event and payload for a simulated event,
// named by its webhook name (accepted, delivered, permanent_fail,
// temporary_fail, opened, clicked, unsubscribed or complained). The mock
// event triggers store it; /mock/webhooks/trigger only sends it.
func buildTriggeredEvent(webhookName string, msg MessageInfo, recipient string, req triggerRequest) (Event, map[string]interface{}) {
	var ev Event
	var payload map[string]interface{}

	switch webhookName {
	case "accepted":
		ev = newRecipientEvent(msg, recipient, "accepted", "info")
		payload = buildEventPayload(ev, msg.DomainName)

	case "delivered":
		ev = newRecipientEvent(msg, recipient, "delivered", "info")
		payload = buildEventPayload(ev, msg.DomainName)
		payload["method"] = "http"
		payload["delivery-status"] = deliveredStatus()

	case "permanent_fail", "temporary_fail":
		temporary := webhookName == "temporary_fail"
		logLevel, severity, reason := "error", "permanent", "bounce"
		if temporary {
			logLevel, severity, reason = "warn", "temporary", "generic"
		}
		if req.Reason != "" {
			reason = req.Reason
		}
		ev = newRecipientEvent(msg, recipient, "failed", logLevel)
		ev.Severity = severity
		ev.Reason = reason
		payload = buildEventPayload(ev, msg.DomainName)
		if temporary {
			payload["delivery-status"] = map[string]interface{}{
				"code":          421,
				"attempt-no":    1,
				"message":       "421 Try again later",
				"description":   "",
				"enhanced-code": "4.2.1",
				"mx-host":       "mock-mx.example.com",
				"bounce-type":   "soft",
				"retry-seconds": 600,
			}
		} else {
			payload["delivery-status"] = map[string]interface{}{
				"code":          550,
				"attempt-no":    1,
				"message":       "550 5.1.1 Mailbox does not exist",
				"description":   "",
				"enhanced-code": "5.1.1",
				"mx-host":       "mock-mx.example.com",
				"bounce-type":   "hard",
			}
		}

	case "opened":
		ev = newRecipientEvent(msg, recipient, "opened", "info")
		payload = buildMinimalPayload(ev, msg.DomainName)
		addClientInfoAndGeo(payload)

	case "clicked":
		ev = newRecipientEvent(msg, recipient, "clicked", "info")
		payload = buildMinimalPayload(ev, msg.DomainName)
		addClientInfoAndGeo(payload)
		url := req.URL
		if url == "" {
			url = "http://example.com"
		}
		payload["url"] = url

	case "unsubscribed":
		ev = newRecipientEvent(msg, recipient, "unsubscribed", "warn")
		payload = buildMinimalPayload(ev, msg.DomainName)
		addClientInfoAndGeo(payload)

	case "complained":
		ev = newRecipientEvent(msg, recipient, "complained", "warn")
		// Standard payload with full message (including headers)
		payload = buildEventPayload(ev, msg.DomainName)
	}
	return ev, payload
}

// triggerAndRespond builds, stores, and sends a simulated event, then writes
// the trigger response once the first POST to each webhook has finished. It
// returns the stored event and whether it succeeded.
func (h *Handlers) triggerAndRespond(w http.ResponseWriter, webhookName, domainName string, msg messageLookup, req triggerRequest) (Event, bool) {
	recipient := triggerRecipient(msg, req.Recipient)
	ev, payload := buildTriggeredEvent(webhookName, msg.info(domainName), recipient, req)
	if err := h.storeEvent(&ev, payload, true); err != nil {
		response.RespondError(w, http.StatusInternalServerError, "Failed to create event")
		return ev, false
	}
	response.RespondJSON(w, http.StatusOK, map[string]interface{}{
		"message":  "Event created",
		"event_id": ev.ID,
	})
	return ev, true
}

// ---------------------------------------------------------------------------
// TriggerDeliver — POST /mock/events/{domain}/deliver/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerDeliver(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}
	h.triggerAndRespond(w, "delivered", domainName, msg, parseTriggerRequest(r))
}

// ---------------------------------------------------------------------------
// TriggerFail — POST /mock/events/{domain}/fail/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerFail(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}

	req := parseTriggerRequest(r)
	webhookName := "permanent_fail"
	if req.Severity == "temporary" {
		webhookName = "temporary_fail"
	}

	ev, ok := h.triggerAndRespond(w, webhookName, domainName, msg, req)
	if !ok {
		return
	}

	// Auto-create bounce entry for permanent failures (unless allowlisted)
	if ev.Severity == "permanent" && !h.isAllowlisted(domainName, ev.Recipient) {
		h.db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "domain_name"}, {Name: "address"}},
			DoUpdates: clause.AssignmentColumns([]string{"code", "error", "updated_at"}),
		}).Create(&bounceLookup{
			DomainName: domainName,
			Address:    ev.Recipient,
			Code:       "550",
			Error:      "Bounced",
		})
	}
}

// ---------------------------------------------------------------------------
// TriggerOpen — POST /mock/events/{domain}/open/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerOpen(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}
	h.triggerAndRespond(w, "opened", domainName, msg, parseTriggerRequest(r))
}

// ---------------------------------------------------------------------------
// TriggerClick — POST /mock/events/{domain}/click/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerClick(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}
	h.triggerAndRespond(w, "clicked", domainName, msg, parseTriggerRequest(r))
}

// ---------------------------------------------------------------------------
// TriggerUnsubscribe — POST /mock/events/{domain}/unsubscribe/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerUnsubscribe(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}
	h.triggerAndRespond(w, "unsubscribed", domainName, msg, parseTriggerRequest(r))
}

// ---------------------------------------------------------------------------
// TriggerComplain — POST /mock/events/{domain}/complain/{message_id}
// ---------------------------------------------------------------------------

func (h *Handlers) TriggerComplain(w http.ResponseWriter, r *http.Request) {
	domainName, msg, ok := h.triggerLookup(w, r)
	if !ok {
		return
	}

	ev, ok := h.triggerAndRespond(w, "complained", domainName, msg, parseTriggerRequest(r))
	if !ok {
		return
	}

	// Auto-create complaint entry (allowlist does NOT prevent this)
	h.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "domain_name"}, {Name: "address"}},
		DoUpdates: clause.AssignmentColumns([]string{"count", "updated_at"}),
	}).Create(&complaintLookup{
		DomainName: domainName,
		Address:    ev.Recipient,
		Count:      1,
	})
}

// ---------------------------------------------------------------------------
// TriggerWebhook — POST /mock/webhooks/trigger
// ---------------------------------------------------------------------------

// webhookNames are the webhooks Mailgun lets you register.
var webhookNames = map[string]bool{
	"accepted": true, "delivered": true, "opened": true, "clicked": true,
	"unsubscribed": true, "complained": true, "permanent_fail": true, "temporary_fail": true,
}

// TriggerWebhook sends a simulated event to the webhooks subscribed to
// event_type (a webhook name such as "permanent_fail") without storing an
// event or changing suppressions. The payload is built exactly like the
// stored events from /mock/events/{domain}/...
func (h *Handlers) TriggerWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Domain    string `json:"domain"`
		EventType string `json:"event_type"`
		Recipient string `json:"recipient"`
		MessageID string `json:"message_id"`
		Severity  string `json:"severity"`
		Reason    string `json:"reason"`
		URL       string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		response.RespondError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	webhookName := body.EventType
	// Accept the event name "failed" too, using severity to pick the webhook.
	if webhookName == "failed" {
		webhookName = WebhookName("failed", body.Severity)
	}
	if !webhookNames[webhookName] {
		response.RespondError(w, http.StatusBadRequest, "Invalid event_type: "+body.EventType)
		return
	}

	var dl domainLookup
	if err := h.db.Where("name = ?", body.Domain).First(&dl).Error; err != nil {
		response.RespondError(w, http.StatusNotFound, "Domain not found")
		return
	}
	// Without a message_id, send a sample message's payload, like the test
	// button on Mailgun's webhook page. A message_id that is not found is an
	// error rather than a payload with empty headers.
	var info MessageInfo
	var recipient string
	if body.MessageID == "" {
		recipient = BareAddress(body.Recipient)
		if recipient == "" {
			recipient = "recipient@example.com"
		}
		random := make([]byte, 8)
		_, _ = rand.Read(random)
		storageKey := fmt.Sprintf("%d.%s@%s", time.Now().Unix(), hex.EncodeToString(random), body.Domain)
		info = MessageInfo{
			DomainName:    body.Domain,
			MessageID:     "<" + storageKey + ">",
			StorageKey:    storageKey,
			From:          "postmaster@" + body.Domain,
			To:            recipient,
			Subject:       "Test webhook",
			Tags:          "[]",
			UserVariables: "{}",
		}
	} else {
		msg, ok := h.findMessage(body.Domain, body.MessageID)
		if !ok {
			response.RespondError(w, http.StatusNotFound, "Message not found")
			return
		}
		info = msg.info(body.Domain)
		recipient = triggerRecipient(msg, body.Recipient)
	}

	req := triggerRequest{Recipient: body.Recipient, Reason: body.Reason, URL: body.URL}
	ev, payload := buildTriggeredEvent(webhookName, info, recipient, req)
	ev.ID = NewEventID()
	h.completePayload(&ev, payload)

	results := h.dispatcher.DispatchAndWait(body.Domain, webhookName, ev.MessageID, payload)

	response.RespondJSON(w, http.StatusOK, map[string]interface{}{
		"message":    "Webhook triggered",
		"deliveries": len(results),
		"event_id":   ev.ID,
		"results":    results,
	})
}
