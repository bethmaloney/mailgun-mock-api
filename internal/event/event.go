package event

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/bethmaloney/mailgun-mock-api/internal/database"
	"github.com/bethmaloney/mailgun-mock-api/internal/mock"
	"github.com/bethmaloney/mailgun-mock-api/internal/pagination"
	"github.com/bethmaloney/mailgun-mock-api/internal/response"
	"github.com/bethmaloney/mailgun-mock-api/internal/webhook"
	ws "github.com/bethmaloney/mailgun-mock-api/internal/websocket"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// GORM Model
// ---------------------------------------------------------------------------

// Event represents a Mailgun event stored in the database. Events are generated
// when messages are sent and track the lifecycle of each message (accepted,
// delivered, failed, etc.).
type Event struct {
	database.BaseModel
	DomainName      string  `gorm:"index"`
	EventType       string  `gorm:"index"`           // "accepted", "delivered", "failed", "rejected", "opened", "clicked", "unsubscribed", "complained"
	Timestamp       float64 `gorm:"index"`            // Unix epoch with microsecond precision
	LogLevel        string                            // "info", "warn", "error"
	MessageID       string  `gorm:"index"`            // Links to stored message
	StorageKey      string                            // Storage key for message retrieval
	Recipient       string  `gorm:"index"`             // Bare address, as Mailgun reports it
	RecipientDomain string
	To              string                            // Full To header of the message (message.headers.to)
	Tags            string                            // JSON array
	UserVariables   string                            // JSON object
	Payload         string                            // Full event JSON payload (varies by type)
	Severity        string                            // "temporary" or "permanent" (failed events only)
	Reason          string                            // e.g., "bounce", "suppress-bounce" (failed events only)
	From            string                            // Sender address (for filtering)
	Subject         string                            // Message subject (for filtering)
}

// NewEventID returns a 22-character URL-safe base64 ID like the ones Mailgun
// gives events (16 random bytes, no padding).
func NewEventID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// BeforeCreate gives events a Mailgun-style ID instead of BaseModel's UUID.
func (e *Event) BeforeCreate(tx *gorm.DB) error {
	if e.ID == "" {
		e.ID = NewEventID()
	}
	return nil
}

// AfterFind trims the blank padding PostgreSQL adds when it stores the
// 22-character ID in BaseModel's char(36) column, so listed IDs match the
// ones sent in webhooks.
func (e *Event) AfterFind(tx *gorm.DB) error {
	e.ID = strings.TrimRight(e.ID, " ")
	return nil
}

// MessageInfo carries the stored-message fields that every event for a
// recipient copies.
type MessageInfo struct {
	DomainName    string
	MessageID     string
	StorageKey    string
	From          string
	To            string // full To header, display names included
	Subject       string
	Tags          string // JSON array
	UserVariables string // JSON object
}

// ParseRecipients splits a To header into bare email addresses, one per
// recipient, dropping display names: `"Priya Nair" <ruth@example.test>, bob@x`
// gives ruth@example.test and bob@x. Mailgun reports bare addresses in an
// event's recipient, envelope.targets and message.recipients.
func ParseRecipients(to string) []string {
	var recipients []string
	if list, err := mail.ParseAddressList(to); err == nil {
		for _, a := range list {
			recipients = append(recipients, a.Address)
		}
		return recipients
	}
	// Not a valid address list as a whole: fall back to a comma split and
	// strip display names where each part parses.
	for _, p := range strings.Split(to, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		recipients = append(recipients, BareAddress(p))
	}
	return recipients
}

// BareAddress returns the email address in addr without its display name, or
// addr trimmed if it does not parse.
func BareAddress(addr string) string {
	if a, err := mail.ParseAddress(addr); err == nil {
		return a.Address
	}
	return strings.TrimSpace(addr)
}

// WebhookName maps an event to the webhook it fires. Mailgun registers
// failures as temporary_fail and permanent_fail but reports them as event
// "failed" with a severity. It returns "" for events with no webhook.
func WebhookName(eventType, severity string) string {
	switch eventType {
	case "failed":
		if severity == "temporary" {
			return "temporary_fail"
		}
		return "permanent_fail"
	case "accepted", "delivered", "opened", "clicked", "unsubscribed", "complained":
		return eventType
	}
	return ""
}

// ---------------------------------------------------------------------------
// Domain lookup helper (avoids importing domain package)
// ---------------------------------------------------------------------------

type domainLookup struct {
	Name string
}

func (domainLookup) TableName() string { return "domains" }

// domainAccountLookup reads the subaccount that owns a domain.
type domainAccountLookup struct {
	Name         string
	SubaccountID *string
}

func (domainAccountLookup) TableName() string { return "domains" }

// accountID returns the account.id Mailgun reports for events on domainName:
// the owning subaccount's ID, or the mock's primary account ID.
func (h *Handlers) accountID(domainName string) string {
	var dl domainAccountLookup
	if err := h.db.Where("name = ?", domainName).First(&dl).Error; err == nil && dl.SubaccountID != nil && *dl.SubaccountID != "" {
		return *dl.SubaccountID
	}
	return mock.AccountID
}

// ---------------------------------------------------------------------------
// Suppression lookup helpers (avoids importing suppression package)
// ---------------------------------------------------------------------------

// bounceLookup is a minimal struct for querying the bounces table
type bounceLookup struct {
	database.BaseModel
	DomainName string
	Address    string
	Code       string
	Error      string
}

func (bounceLookup) TableName() string { return "bounces" }

// complaintLookup is a minimal struct for querying the complaints table
type complaintLookup struct {
	database.BaseModel
	DomainName string
	Address    string
	Count      int
}

func (complaintLookup) TableName() string { return "complaints" }

// unsubscribeLookup is a minimal struct for querying the unsubscribes table
type unsubscribeLookup struct {
	database.BaseModel
	DomainName string
	Address    string
	Tags       string
}

func (unsubscribeLookup) TableName() string { return "unsubscribes" }

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// Handlers holds the database connection and mock configuration for event endpoints.
type Handlers struct {
	db         *gorm.DB
	config     *mock.MockConfig
	hub        *ws.Hub
	dispatcher *webhook.Dispatcher
}

// SetDispatcher sets the webhook dispatcher that POSTs every new event to its
// subscribed webhook URLs. Without one, events are stored but no webhooks
// are sent.
func (h *Handlers) SetDispatcher(d *webhook.Dispatcher) {
	h.dispatcher = d
}

// saveEvent gives ev its ID, completes its payload with the fields every
// Mailgun event carries, stores it, broadcasts it to the UI, and sends it to
// the matching webhooks in the background.
func (h *Handlers) saveEvent(ev *Event, payload map[string]interface{}) error {
	return h.storeEvent(ev, payload, false)
}

// storeEvent is saveEvent; with waitForWebhooks it returns only after the
// first POST to each webhook URL, which the mock trigger endpoints use so
// tests see the webhook as soon as the trigger returns.
func (h *Handlers) storeEvent(ev *Event, payload map[string]interface{}, waitForWebhooks bool) error {
	if ev.ID == "" {
		ev.ID = NewEventID()
	}
	h.completePayload(ev, payload)
	payloadJSON, _ := json.Marshal(payload)
	ev.Payload = string(payloadJSON)

	if err := h.db.Create(ev).Error; err != nil {
		return err
	}
	h.broadcastEventNew(ev.DomainName, ev.EventType)
	if name := WebhookName(ev.EventType, ev.Severity); name != "" {
		if waitForWebhooks {
			h.dispatcher.DispatchAndWait(ev.DomainName, name, ev.MessageID, payload)
		} else {
			h.dispatcher.Dispatch(ev.DomainName, name, ev.MessageID, payload)
		}
	}
	return nil
}

// completePayload sets the event ID and the domain.name and account.id
// fields Mailgun added to event and webhook payloads in February 2026.
func (h *Handlers) completePayload(ev *Event, payload map[string]interface{}) {
	payload["id"] = ev.ID
	payload["domain"] = map[string]interface{}{"name": ev.DomainName}
	payload["account"] = map[string]interface{}{"id": h.accountID(ev.DomainName)}
}

// SetHub sets the WebSocket hub used for broadcasting events.
func (h *Handlers) SetHub(hub *ws.Hub) {
	h.hub = hub
}

// NewHandlers creates a new Handlers instance.
func NewHandlers(db *gorm.DB, config *mock.MockConfig) *Handlers {
	return &Handlers{db: db, config: config}
}

// ResetForTests deletes all event data. Call this in tests that need a clean
// database state (e.g. when using a shared in-memory SQLite DB).
func ResetForTests(db *gorm.DB) {
	db.Unscoped().Where("1 = 1").Delete(&Event{})
}

// broadcastEventNew sends an event.new WebSocket message if a hub is configured.
func (h *Handlers) broadcastEventNew(domainName, eventType string) {
	if h.hub != nil {
		h.hub.Broadcast <- ws.BroadcastMessage{
			Type: "event.new",
			Data: map[string]string{"domain": domainName, "event": eventType},
		}
	}
}

// ---------------------------------------------------------------------------
// ListEvents — GET /v3/{domain_name}/events
// ---------------------------------------------------------------------------

// ListEvents handles GET /v3/{domain_name}/events.
// It returns events filtered by the query parameters.
func (h *Handlers) ListEvents(w http.ResponseWriter, r *http.Request) {
	domainName := chi.URLParam(r, "domain_name")

	// Verify domain exists
	var dl domainLookup
	if err := h.db.Where("name = ?", domainName).First(&dl).Error; err != nil {
		response.RespondError(w, http.StatusNotFound, "Domain not found")
		return
	}

	q := r.URL.Query()

	// Parse limit
	limit := 100
	if v := q.Get("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 300 {
		limit = 300
	}

	// Parse begin/end times
	var beginTS, endTS float64
	var hasBegin, hasEnd bool

	if v := q.Get("begin"); v != "" {
		ts, err := parseTimestamp(v)
		if err != nil {
			response.RespondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid begin format: %v", err))
			return
		}
		beginTS = ts
		hasBegin = true
	}

	if v := q.Get("end"); v != "" {
		ts, err := parseTimestamp(v)
		if err != nil {
			response.RespondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid end format: %v", err))
			return
		}
		endTS = ts
		hasEnd = true
	}

	// Parse order direction (needed before cursor logic)
	ascending := q.Get("ascending") == "yes"

	// Build query
	query := h.db.Where("domain_name = ?", domainName)

	// Handle cursor-based pagination: decode page/pivot params
	pageParam := q.Get("page")
	pivotParam := q.Get("pivot")
	if pageParam != "" && pivotParam != "" {
		cursorData, err := pagination.DecodeCursor(pivotParam)
		if err == nil {
			cursorTS := cursorData["timestamp"]
			cursorID := cursorData["id"]
			if cursorTS != "" && cursorID != "" {
				tsVal, parseErr := strconv.ParseFloat(cursorTS, 64)
				if parseErr == nil {
					if ascending {
						query = query.Where("(timestamp > ? OR (timestamp = ? AND id > ?))", tsVal, tsVal, cursorID)
					} else {
						query = query.Where("(timestamp < ? OR (timestamp = ? AND id < ?))", tsVal, tsVal, cursorID)
					}
				}
			}
		}
	}

	// Event type filter (supports OR)
	if eventFilter := q.Get("event"); eventFilter != "" {
		types := parseEventTypeFilter(eventFilter)
		if len(types) == 1 {
			query = query.Where("event_type = ?", types[0])
		} else if len(types) > 1 {
			query = query.Where("event_type IN ?", types)
		}
	}

	// Recipient filter
	if recipient := q.Get("recipient"); recipient != "" {
		query = query.Where("recipient = ?", recipient)
	}

	// To filter (maps to recipient in the mock; Mailgun uses "to" for the MIME To header)
	if toFilter := q.Get("to"); toFilter != "" {
		query = query.Where("recipient LIKE ?", fmt.Sprintf("%%%s%%", toFilter))
	}

	// Message-ID filter
	if messageID := q.Get("message-id"); messageID != "" {
		query = query.Where("message_id = ?", messageID)
	}

	// Severity filter
	if severity := q.Get("severity"); severity != "" {
		query = query.Where("severity = ?", severity)
	}

	// Tags filter (JSON LIKE)
	if tags := q.Get("tags"); tags != "" {
		query = query.Where("tags LIKE ?", fmt.Sprintf("%%\"%s\"%%", tags))
	}

	// From filter
	if from := q.Get("from"); from != "" {
		query = query.Where("\"from\" LIKE ?", fmt.Sprintf("%%%s%%", from))
	}

	// Subject filter
	if subject := q.Get("subject"); subject != "" {
		query = query.Where("subject LIKE ?", fmt.Sprintf("%%%s%%", subject))
	}

	// Time range
	if hasBegin {
		query = query.Where("timestamp >= ?", beginTS)
	}
	if hasEnd {
		query = query.Where("timestamp <= ?", endTS)
	}

	// Order
	if ascending {
		query = query.Order("timestamp ASC, id ASC")
	} else {
		query = query.Order("timestamp DESC, id DESC")
	}

	// Fetch limit+1 to determine if there are more results
	var events []Event
	query.Limit(limit + 1).Find(&events)

	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}

	// Build response items
	items := make([]map[string]interface{}, 0, len(events))
	for _, ev := range events {
		items = append(items, buildEventResponseItem(ev, domainName))
	}

	// Build paging URLs
	baseURL := fmt.Sprintf("http://%s/v3/%s/events", r.Host, domainName)
	if r.Host == "" {
		baseURL = fmt.Sprintf("http://localhost/v3/%s/events", domainName)
	}

	var cursor string
	if len(events) > 0 {
		lastEvent := events[len(events)-1]
		cursor = pagination.EncodeCursor(map[string]string{
			"timestamp": fmt.Sprintf("%.6f", lastEvent.Timestamp),
			"id":        lastEvent.ID,
		})
	}

	paging := pagination.GeneratePagingURLs(baseURL, limit, cursor, hasMore)

	resp := map[string]interface{}{
		"items":  items,
		"paging": paging,
	}

	response.RespondJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Event Generation
// ---------------------------------------------------------------------------

// newRecipientEvent builds an event of eventType for one recipient of msg.
func newRecipientEvent(msg MessageInfo, recipient, eventType, logLevel string) Event {
	return Event{
		DomainName:      msg.DomainName,
		EventType:       eventType,
		Timestamp:       float64(time.Now().UnixMicro()) / 1e6,
		LogLevel:        logLevel,
		MessageID:       msg.MessageID,
		StorageKey:      msg.StorageKey,
		Recipient:       recipient,
		RecipientDomain: extractDomain(recipient),
		To:              msg.To,
		Tags:            msg.Tags,
		UserVariables:   msg.UserVariables,
		From:            msg.From,
		Subject:         msg.Subject,
	}
}

// GenerateAcceptedEvent creates an "accepted" event for a recipient when a
// message is sent. It is called by the message sending handler. recipient
// must be a bare address (see ParseRecipients).
func (h *Handlers) GenerateAcceptedEvent(msg MessageInfo, recipient string) error {
	ev := newRecipientEvent(msg, recipient, "accepted", "info")
	return h.saveEvent(&ev, buildEventPayload(ev, msg.DomainName))
}

// deliveredStatus is the delivery-status block of a successful delivery.
func deliveredStatus() map[string]interface{} {
	return map[string]interface{}{
		"code":                 250,
		"attempt-no":           1,
		"message":              "OK",
		"description":          "",
		"mx-host":              "mock-mx.example.com",
		"session-seconds":      0.1,
		"tls":                  true,
		"certificate-verified": true,
		"utf8":                 true,
	}
}

// GenerateDeliveryEvent creates a "delivered" event for a recipient. It is
// called after an accepted event when auto-delivery is enabled.
func (h *Handlers) GenerateDeliveryEvent(msg MessageInfo, recipient string) error {
	ev := newRecipientEvent(msg, recipient, "delivered", "info")
	payload := buildEventPayload(ev, msg.DomainName)
	payload["delivery-status"] = deliveredStatus()
	return h.saveEvent(&ev, payload)
}

// ---------------------------------------------------------------------------
// Suppression Checking
// ---------------------------------------------------------------------------

// CheckSuppression checks if a recipient is on any suppression list for the domain.
// Returns the suppression reason (e.g., "suppress-bounce") or "" if not suppressed.
// messageTags should be a JSON array string of the message's tags.
func (h *Handlers) CheckSuppression(domainName, recipient, messageTags string) string {
	// 1. Check bounce list
	var bounce bounceLookup
	if err := h.db.Where("domain_name = ? AND address = ?", domainName, recipient).First(&bounce).Error; err == nil {
		return "suppress-bounce"
	}

	// 2. Check complaint list
	var complaint complaintLookup
	if err := h.db.Where("domain_name = ? AND address = ?", domainName, recipient).First(&complaint).Error; err == nil {
		return "suppress-complaint"
	}

	// 3. Check unsubscribe list
	var unsub unsubscribeLookup
	if err := h.db.Where("domain_name = ? AND address = ?", domainName, recipient).First(&unsub).Error; err == nil {
		// Parse the unsubscribe tags
		var unsubTags []string
		if unsub.Tags != "" {
			_ = json.Unmarshal([]byte(unsub.Tags), &unsubTags)
		}

		// If tags contain "*", always suppress
		for _, tag := range unsubTags {
			if tag == "*" {
				return "suppress-unsubscribe"
			}
		}

		// Parse the message tags
		var msgTags []string
		if messageTags != "" && messageTags != "[]" {
			_ = json.Unmarshal([]byte(messageTags), &msgTags)
		}

		// Check if any unsubscribe tag matches any message tag
		for _, unsubTag := range unsubTags {
			for _, msgTag := range msgTags {
				if unsubTag == msgTag {
					return "suppress-unsubscribe"
				}
			}
		}
	}

	return ""
}

// GenerateSuppressionFailedEvent creates a "failed" event for a recipient
// that is on a suppression list. The reason should be one of
// "suppress-bounce", "suppress-complaint", or "suppress-unsubscribe".
func (h *Handlers) GenerateSuppressionFailedEvent(msg MessageInfo, recipient, reason string) error {
	ev := newRecipientEvent(msg, recipient, "failed", "error")
	ev.Severity = "permanent"
	ev.Reason = reason

	payload := buildEventPayload(ev, msg.DomainName)

	// Determine description based on reason
	var description string
	switch reason {
	case "suppress-bounce":
		description = "Not delivering to previously bounced address"
	case "suppress-complaint":
		description = "Not delivering to a user who marked your messages as spam"
	case "suppress-unsubscribe":
		description = "Not delivering to unsubscribed address"
	default:
		description = "Suppressed"
	}

	// Add delivery-status block
	payload["delivery-status"] = map[string]interface{}{
		"code":          550,
		"attempt-no":    1,
		"description":   description,
		"message":       description,
		"enhanced-code": "5.1.1",
		"bounce-type":   "hard",
	}

	return h.saveEvent(&ev, payload)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// parseTimestamp parses a time string as either a Unix epoch float or RFC 2822/RFC 1123Z date.
func parseTimestamp(s string) (float64, error) {
	// Try Unix epoch float first
	if ts, err := strconv.ParseFloat(s, 64); err == nil {
		return ts, nil
	}

	// Try RFC 1123Z (RFC 2822 compatible)
	if t, err := time.Parse(time.RFC1123Z, s); err == nil {
		return float64(t.UnixMicro()) / 1e6, nil
	}

	// Try RFC 1123
	if t, err := time.Parse(time.RFC1123, s); err == nil {
		return float64(t.UnixMicro()) / 1e6, nil
	}

	return 0, fmt.Errorf("unrecognized time format: %q", s)
}

// parseEventTypeFilter splits an event type filter that may contain OR.
func parseEventTypeFilter(filter string) []string {
	// Check for OR (case insensitive)
	parts := strings.Split(filter, " OR ")
	if len(parts) == 1 {
		// Try lowercase "or"
		parts = strings.Split(filter, " or ")
	}
	var types []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			types = append(types, p)
		}
	}
	return types
}

// extractDomain returns the domain part of an email address.
func extractDomain(email string) string {
	parts := strings.SplitN(email, "@", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return ""
}

// buildEventPayload builds the JSON payload map for an event.
func buildEventPayload(ev Event, domainName string) map[string]interface{} {
	// Parse tags
	var tags []string
	if ev.Tags != "" && ev.Tags != "[]" {
		_ = json.Unmarshal([]byte(ev.Tags), &tags)
	}
	if tags == nil {
		tags = []string{}
	}

	// Parse user variables
	var userVars map[string]interface{}
	if ev.UserVariables != "" && ev.UserVariables != "{}" {
		_ = json.Unmarshal([]byte(ev.UserVariables), &userVars)
	}
	if userVars == nil {
		userVars = map[string]interface{}{}
	}

	toHeader := ev.To
	if toHeader == "" {
		toHeader = ev.Recipient
	}

	payload := map[string]interface{}{
		"id":               ev.ID,
		"event":            ev.EventType,
		"timestamp":        ev.Timestamp,
		"log-level":        ev.LogLevel,
		"recipient":        ev.Recipient,
		"recipient-domain": ev.RecipientDomain,
		"envelope": map[string]interface{}{
			"sender":     ev.From,
			"transport":  "http",
			"targets":    ev.Recipient,
			"sending-ip": "127.0.0.1",
		},
		"message": map[string]interface{}{
			"headers": map[string]interface{}{
				"to":         toHeader,
				"message-id": ev.MessageID,
				"from":       ev.From,
				"subject":    ev.Subject,
			},
			"attachments": []interface{}{},
			"recipients":  []string{ev.Recipient},
			"size":        0,
		},
		"flags": map[string]interface{}{
			"is-authenticated": true,
			"is-test-mode":     false,
			"is-system-test":   false,
		},
		"tags":           tags,
		"user-variables": userVars,
		"storage": map[string]interface{}{
			"key": ev.StorageKey,
			"url": fmt.Sprintf("http://localhost/v3/domains/%s/messages/%s", domainName, ev.StorageKey),
		},
		"domain": map[string]interface{}{"name": domainName},
	}

	// Add method field for accepted and delivered events (API-sent messages use "http")
	if ev.EventType == "accepted" || ev.EventType == "delivered" {
		payload["method"] = "http"
	}

	if ev.Severity != "" {
		payload["severity"] = ev.Severity
	}
	if ev.Reason != "" {
		payload["reason"] = ev.Reason
	}

	return payload
}

// buildEventResponseItem creates the JSON response representation of an event.
func buildEventResponseItem(ev Event, domainName string) map[string]interface{} {
	// Try to use the stored payload first
	if ev.Payload != "" {
		var payload map[string]interface{}
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err == nil {
			// Override the ID with the actual event ID (payload was generated before ID was set)
			payload["id"] = ev.ID
			return payload
		}
	}

	// Fall back to reconstructing from fields
	return buildEventPayload(ev, domainName)
}
