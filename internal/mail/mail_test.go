package mail

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBrevoSend(t *testing.T) {
	var gotMethod, gotPath, gotKey, gotContentType string
	var payload struct {
		Sender struct {
			Email string `json:"email"`
			Name  string `json:"name"`
		} `json:"sender"`
		To []struct {
			Email string `json:"email"`
		} `json:"to"`
		Subject     string `json:"subject"`
		TextContent string `json:"textContent"`
		HTMLContent string `json:"htmlContent"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotKey = r.Header.Get("api-key")
		gotContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("request body is not the Brevo payload: %v (%s)", err, body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"messageId":"<abc@example.test>"}`))
	}))
	defer srv.Close()

	b := &Brevo{
		APIKey:      "test-key",
		FromAddress: "no-reply@orbit.test",
		FromName:    "ORBIT",
		Endpoint:    srv.URL + "/v3/smtp/email",
		Client:      srv.Client(),
	}
	err := b.Send(context.Background(), Message{
		To:      "user@example.test",
		Subject: "Verify your ORBIT email",
		Text:    "plain body",
		HTML:    "<p>html body</p>",
	})
	if err != nil {
		t.Fatalf("Send returned error: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v3/smtp/email" {
		t.Errorf("request = %s %s, want POST /v3/smtp/email", gotMethod, gotPath)
	}
	if gotKey != "test-key" {
		t.Errorf("api-key header = %q, want test-key", gotKey)
	}
	if !strings.HasPrefix(gotContentType, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	if payload.Sender.Email != "no-reply@orbit.test" || payload.Sender.Name != "ORBIT" {
		t.Errorf("sender = %+v", payload.Sender)
	}
	if len(payload.To) != 1 || payload.To[0].Email != "user@example.test" {
		t.Errorf("to = %+v", payload.To)
	}
	if payload.Subject != "Verify your ORBIT email" || payload.TextContent != "plain body" || payload.HTMLContent != "<p>html body</p>" {
		t.Errorf("message fields did not round-trip: %+v", payload)
	}
}

func TestBrevoSendErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Key not found"}`))
	}))
	defer srv.Close()

	b := &Brevo{
		APIKey:      "bad-key",
		FromAddress: "no-reply@orbit.test",
		Endpoint:    srv.URL,
		Client:      srv.Client(),
	}
	err := b.Send(context.Background(), Message{To: "user@example.test", Subject: "Hi", Text: "body"})
	if err == nil {
		t.Fatal("expected error for non-2xx Brevo response")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Key not found") {
		t.Errorf("error = %q, want status and response body", err)
	}

	// A dead endpoint is an error, not a panic or silent success.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := closed.URL
	closed.Close()
	b.Endpoint = url
	b.Client = closed.Client()
	if err := b.Send(context.Background(), Message{To: "user@example.test", Subject: "Hi", Text: "body"}); err == nil {
		t.Error("expected network error for an unreachable endpoint")
	}
}

func TestNewBrevoDefaults(t *testing.T) {
	b := NewBrevo("key", "no-reply@orbit.test", "ORBIT", nil)
	if b.Endpoint != brevoEndpoint {
		t.Errorf("Endpoint = %q, want %q", b.Endpoint, brevoEndpoint)
	}
	if b.Client == nil || b.Client.Timeout != brevoTimeout {
		t.Errorf("Client timeout not set to %v", brevoTimeout)
	}
}

func TestLogMailerNeverFails(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := &LogMailer{Logger: logger}
	if err := m.Send(context.Background(), Message{To: "user@example.test", Subject: "Hi", Text: "body"}); err != nil {
		t.Errorf("LogMailer.Send error = %v, want nil", err)
	}
	// A zero LogMailer falls back to slog.Default instead of panicking.
	var zero LogMailer
	if err := zero.Send(context.Background(), Message{To: "user@example.test", Subject: "Hi", Text: "body"}); err != nil {
		t.Errorf("zero LogMailer.Send error = %v, want nil", err)
	}
}

func TestBrevoTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	b := &Brevo{
		APIKey:      "key",
		FromAddress: "no-reply@orbit.test",
		Endpoint:    srv.URL,
		Client:      &http.Client{Timeout: 20 * time.Millisecond},
	}
	err := b.Send(context.Background(), Message{To: "user@example.test", Subject: "Hi", Text: "body"})
	if err == nil || !strings.Contains(err.Error(), "brevo: send") {
		t.Errorf("timeout error = %v, want a send timeout", err)
	}
}
