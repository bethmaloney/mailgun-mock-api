package mock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/bethmaloney/mailgun-mock-api/internal/config"
	"github.com/bethmaloney/mailgun-mock-api/internal/response"
	ws "github.com/bethmaloney/mailgun-mock-api/internal/websocket"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

// HealthHandler returns a simple health check response.
func HealthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// EventGenerationConfig holds event generation settings.
type EventGenerationConfig struct {
	AutoDeliver               bool    `json:"auto_deliver"`
	DeliveryDelayMs           int     `json:"delivery_delay_ms"`
	DefaultDeliveryStatusCode int     `json:"default_delivery_status_code"`
	AutoFailRate              float64 `json:"auto_fail_rate"`
}

// DomainBehaviorConfig holds domain behavior settings.
type DomainBehaviorConfig struct {
	DomainAutoVerify bool   `json:"domain_auto_verify"`
	SandboxDomain    string `json:"sandbox_domain"`
}

// WebhookDeliveryConfig holds webhook delivery settings.
//
// WebhookRetryMode controls what happens when a webhook URL answers anything
// other than 200 or 406: "immediate" retries straight away (same number of
// attempts as Mailgun, no waiting, so tests can exercise retries), and
// "realistic" waits Mailgun's real schedule of 5m, 10m, 15m, 1h, 2h and 4h.
type WebhookDeliveryConfig struct {
	WebhookRetryMode string `json:"webhook_retry_mode"`
	WebhookTimeoutMs int    `json:"webhook_timeout_ms"`
}

// APIErrorsConfig makes the sending endpoints (/messages and /messages.mime)
// answer an error instead of accepting the message, so clients' retry
// handling can be tested.
type APIErrorsConfig struct {
	// MessagesStatusCode is the HTTP status to answer, such as 429, 500 or
	// 503. 0 turns error simulation off.
	MessagesStatusCode int `json:"messages_status_code"`
	// RetryAfterSeconds sets a Retry-After header on the error response when
	// greater than 0.
	RetryAfterSeconds int `json:"retry_after_seconds"`
	// FailCount limits how many send requests fail. Each simulated error
	// decrements it, and sending succeeds again once it reaches 0. A value of
	// 0 means every request fails while MessagesStatusCode is set.
	FailCount int `json:"fail_count"`
}

// AuthenticationConfig holds authentication settings.
type AuthenticationConfig struct {
	AuthMode   string `json:"auth_mode"`
	SigningKey  string `json:"signing_key"`
}

// StorageConfig holds storage settings.
type StorageConfig struct {
	StoreAttachmentBytes bool `json:"store_attachment_bytes"`
	MaxMessages          int  `json:"max_messages"`
	MaxEvents            int  `json:"max_events"`
}

// MockConfig holds the full mock configuration.
type MockConfig struct {
	EventGeneration EventGenerationConfig `json:"event_generation"`
	DomainBehavior  DomainBehaviorConfig  `json:"domain_behavior"`
	WebhookDelivery WebhookDeliveryConfig `json:"webhook_delivery"`
	Authentication  AuthenticationConfig  `json:"authentication"`
	Storage         StorageConfig         `json:"storage"`
	APIErrors       APIErrorsConfig       `json:"api_errors"`
}

// AccountID is the mock's primary account ID. Mailgun includes it as
// account.id in event and webhook payloads; events for a subaccount's domain
// carry the subaccount ID instead.
const AccountID = "5f0c7a2e9b1d4c3a8e6f1b2d"

// configMu guards MockConfig fields that change while the mock is serving:
// config updates and resets, the API-error countdown in SimulatedAPIError,
// signing-key rotation, and the background webhook deliveries that read them.
var configMu sync.Mutex

// Snapshot returns a copy of cfg taken under the config lock.
func Snapshot(cfg *MockConfig) MockConfig {
	configMu.Lock()
	defer configMu.Unlock()
	return *cfg
}

// Update changes cfg under the config lock.
func Update(cfg *MockConfig, fn func(*MockConfig)) {
	configMu.Lock()
	defer configMu.Unlock()
	fn(cfg)
}

// SimulatedAPIError writes the configured API error response and returns
// true when error simulation is on for the sending endpoints. Handlers call
// it before doing any work.
func SimulatedAPIError(w http.ResponseWriter, cfg *MockConfig) bool {
	if cfg == nil {
		return false
	}
	configMu.Lock()
	ae := &cfg.APIErrors
	status := ae.MessagesStatusCode
	if status == 0 {
		configMu.Unlock()
		return false
	}
	retryAfter := ae.RetryAfterSeconds
	if ae.FailCount > 0 {
		ae.FailCount--
		if ae.FailCount == 0 {
			// Last simulated failure: switch simulation off so the next
			// request succeeds.
			ae.MessagesStatusCode = 0
		}
	}
	configMu.Unlock()

	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	msg := http.StatusText(status)
	if msg == "" {
		msg = "Simulated error"
	}
	response.RespondError(w, status, msg)
	return true
}

// defaultConfig returns a MockConfig initialized with default values.
func defaultConfig() MockConfig {
	return MockConfig{
		EventGeneration: EventGenerationConfig{
			AutoDeliver:               true,
			DeliveryDelayMs:           0,
			DefaultDeliveryStatusCode: 250,
			AutoFailRate:              0.0,
		},
		DomainBehavior: DomainBehaviorConfig{
			DomainAutoVerify: true,
			SandboxDomain:    "sandbox123.mailgun.org",
		},
		WebhookDelivery: WebhookDeliveryConfig{
			WebhookRetryMode: "immediate",
			WebhookTimeoutMs: 5000,
		},
		Authentication: AuthenticationConfig{
			AuthMode:   "accept_any",
			SigningKey:  "key-mock-signing-key-000000000000",
		},
		Storage: StorageConfig{
			StoreAttachmentBytes: false,
			MaxMessages:          0,
			MaxEvents:            0,
		},
		APIErrors: APIErrorsConfig{},
	}
}

// Handlers holds the database connection and mock configuration.
type Handlers struct {
	db         *gorm.DB
	config     MockConfig
	hub        *ws.Hub
	cfg        *config.Config
	resetGuard func(clearData func() error) error
}

// OnReset sets a function that ResetAll runs its data clearing through: guard
// must call clearData once and return its error. The webhook dispatcher uses it to
// cancel deliveries and hold off new ones until the old webhook subscriptions
// are deleted.
func (h *Handlers) OnReset(guard func(clearData func() error) error) {
	h.resetGuard = guard
}

// SetHub sets the WebSocket hub used for broadcasting events.
func (h *Handlers) SetHub(hub *ws.Hub) {
	h.hub = hub
}

// NewHandlers creates a new Handlers instance with default configuration.
func NewHandlers(db *gorm.DB, cfg *config.Config) *Handlers {
	if cfg == nil {
		cfg = &config.Config{AuthMode: "disabled"}
	}
	return &Handlers{
		db:     db,
		config: defaultConfig(),
		cfg:    cfg,
	}
}

// Config returns a pointer to the mock configuration.
func (h *Handlers) Config() *MockConfig {
	return &h.config
}

// GetConfig returns the current mock configuration as JSON.
func (h *Handlers) GetConfig(w http.ResponseWriter, r *http.Request) {
	response.RespondJSON(w, http.StatusOK, Snapshot(&h.config))
}

// UpdateConfig applies a partial update to the mock configuration.
func (h *Handlers) UpdateConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		response.RespondError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}
	defer r.Body.Close()

	if len(body) == 0 {
		response.RespondError(w, http.StatusBadRequest, "Request body is empty")
		return
	}

	// Parse the incoming JSON into a raw map to identify which sections are provided.
	var incoming map[string]json.RawMessage
	if err := json.Unmarshal(body, &incoming); err != nil {
		response.RespondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	// Merge into a copy and keep it only if every section is valid, so a
	// rejected request changes nothing.
	configMu.Lock()
	next := h.config
	err = applyConfigUpdate(&next, incoming)
	if err == nil {
		h.config = next
	}
	snapshot := h.config
	configMu.Unlock()
	if err != nil {
		response.RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	response.RespondJSON(w, http.StatusOK, snapshot)
}

// applyConfigUpdate merges each section present in incoming into cfg.
func applyConfigUpdate(cfg *MockConfig, incoming map[string]json.RawMessage) error {
	sections := []struct {
		name   string
		target interface{}
	}{
		{"event_generation", &cfg.EventGeneration},
		{"domain_behavior", &cfg.DomainBehavior},
		{"webhook_delivery", &cfg.WebhookDelivery},
		{"authentication", &cfg.Authentication},
		{"storage", &cfg.Storage},
	}
	for _, sec := range sections {
		if raw, ok := incoming[sec.name]; ok {
			if err := mergeJSON(raw, sec.target); err != nil {
				return fmt.Errorf("Invalid %s: %v", sec.name, err)
			}
		}
	}
	if raw, ok := incoming["api_errors"]; ok {
		ae := &cfg.APIErrors
		err := mergeJSON(raw, ae)
		if err == nil && ae.MessagesStatusCode != 0 && (ae.MessagesStatusCode < 400 || ae.MessagesStatusCode > 599) {
			err = fmt.Errorf("messages_status_code must be 0 or between 400 and 599")
		}
		if err == nil && (ae.RetryAfterSeconds < 0 || ae.FailCount < 0) {
			err = fmt.Errorf("retry_after_seconds and fail_count must not be negative")
		}
		if err != nil {
			return fmt.Errorf("Invalid api_errors: %v", err)
		}
	}
	return nil
}

// mergeJSON unmarshals raw JSON on top of an existing struct, overwriting only
// the fields present in the JSON while keeping other fields at their current values.
// Returns an error if the JSON cannot be unmarshalled into the target.
func mergeJSON(raw json.RawMessage, target interface{}) error {
	return json.Unmarshal(raw, target)
}

// resetTables is the list of all tables to truncate on reset,
// ordered children-first to respect foreign key constraints.
var resetTables = []string{
	// Children / join tables first
	"sending_limits",
	"ip_pool_ips",
	"domain_ips",
	"domain_pools",
	"dns_records",
	"smtp_credentials",
	"attachments",
	"template_versions",
	"mailing_list_members",
	"webhook_deliveries",
	// Then parents / standalone tables
	"events",
	"stored_messages",
	"bounces",
	"complaints",
	"unsubscribes",
	"allowlist_entries",
	"templates",
	"tags",
	"mailing_lists",
	"domain_webhooks",
	"account_webhooks",
	"routes",
	"api_keys",
	"managed_api_keys",
	"ip_allowlist_entries",
	"ips",
	"ip_pools",
	"subaccounts",
	"domains",
}

// ResetAll clears all stored data and resets configuration to defaults.
func (h *Handlers) ResetAll(w http.ResponseWriter, r *http.Request) {
	clearData := func() error {
		for _, table := range resetTables {
			if err := h.db.Exec("DELETE FROM " + table).Error; err != nil {
				// Skip tables that don't exist (e.g. in test DBs without full migrations).
				if strings.Contains(err.Error(), "no such table") {
					continue
				}
				return fmt.Errorf("failed to clear table %s: %v", table, err)
			}
		}
		return nil
	}
	var err error
	if h.resetGuard != nil {
		err = h.resetGuard(clearData)
	} else {
		err = clearData()
	}
	if err != nil {
		response.RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	Update(&h.config, func(c *MockConfig) { *c = defaultConfig() })
	response.RespondSuccess(w, "All data has been reset")
	if h.hub != nil {
		h.hub.Broadcast <- ws.BroadcastMessage{Type: "data.reset", Data: nil}
	}
}

// ResetDomain resets data for a specific domain.
func (h *Handlers) ResetDomain(w http.ResponseWriter, r *http.Request) {
	domain := chi.URLParam(r, "domain")
	// TODO: Clear stored data for the specified domain.
	response.RespondSuccess(w, fmt.Sprintf("Data for domain %s has been reset", domain))
}

// ResetMessages clears all stored messages and events.
func (h *Handlers) ResetMessages(w http.ResponseWriter, r *http.Request) {
	for _, table := range []string{"attachments", "events", "stored_messages"} {
		if err := h.db.Exec("DELETE FROM " + table).Error; err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			response.RespondError(w, http.StatusInternalServerError,
				fmt.Sprintf("failed to clear table %s: %v", table, err))
			return
		}
	}
	response.RespondSuccess(w, "Messages and events have been reset")
}
