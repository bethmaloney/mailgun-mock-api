package message_test

import (
	"net/http"
	"testing"
)

// With api_errors set, /messages answers the chosen status (with Retry-After
// when configured) and stores nothing; after fail_count failures it accepts
// messages again.
func TestSendMessage_SimulatedAPIErrors(t *testing.T) {
	db := setupTestDB(t)
	cfg := defaultConfig()
	router := setupRouter(db, cfg)
	domainName := "errors.example.com"
	createTestDomain(t, router, domainName)

	fields := map[string]string{
		"from":    "sender@errors.example.com",
		"to":      "recipient@example.com",
		"subject": "Retry me",
		"text":    "Hello",
	}

	// The test database is shared, so compare against the count before the
	// failed sends rather than expecting an empty table.
	var storedBefore int64
	db.Table("stored_messages").Count(&storedBefore)

	cfg.APIErrors.MessagesStatusCode = http.StatusTooManyRequests
	cfg.APIErrors.RetryAfterSeconds = 7
	cfg.APIErrors.FailCount = 2

	for attempt := 1; attempt <= 2; attempt++ {
		rec := sendMessage(t, router, domainName, fields)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d: expected 429, got %d: %s", attempt, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "7" {
			t.Errorf("attempt %d: expected Retry-After 7, got %q", attempt, got)
		}
		var body map[string]string
		decodeJSON(t, rec, &body)
		if body["message"] == "" {
			t.Errorf("attempt %d: expected a JSON error message, got %v", attempt, body)
		}
	}

	var stored int64
	db.Table("stored_messages").Count(&stored)
	if stored != storedBefore {
		t.Errorf("expected no messages stored by simulated errors, got %d new", stored-storedBefore)
	}

	rec := sendMessage(t, router, domainName, fields)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the third send to succeed once fail_count ran out, got %d: %s", rec.Code, rec.Body.String())
	}
	if cfg.APIErrors.MessagesStatusCode != 0 {
		t.Errorf("expected simulation to switch off after fail_count, got %+v", cfg.APIErrors)
	}
}

// A 503 with no fail count fails every send, on both sending endpoints, and
// sends no Retry-After unless one is configured.
func TestSendMessage_SimulatedAPIErrorsWithoutFailCount(t *testing.T) {
	db := setupTestDB(t)
	cfg := defaultConfig()
	router := setupRouter(db, cfg)
	domainName := "errors.example.com"
	createTestDomain(t, router, domainName)
	cfg.APIErrors.MessagesStatusCode = http.StatusServiceUnavailable

	for i := 0; i < 3; i++ {
		rec := sendMessage(t, router, domainName, map[string]string{
			"from": "sender@errors.example.com", "to": "recipient@example.com", "subject": "x", "text": "x",
		})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("send %d: expected 503, got %d", i+1, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "" {
			t.Errorf("send %d: expected no Retry-After, got %q", i+1, got)
		}
	}

	rec := sendMIMEMessage(t, router, domainName, "recipient@example.com", []byte("Subject: x\r\n\r\nx"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("messages.mime: expected 503, got %d", rec.Code)
	}
}
