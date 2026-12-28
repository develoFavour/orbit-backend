// Package mail sends outbound email through a provider-agnostic interface.
//
// Brevo is the production adapter. Development uses LogMailer when Brevo is
// not configured so the local flow works without a key; tests use a fake.
package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Message is one plain-text + HTML email.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
}

// Mailer is the only capability the identity service needs from email.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

const (
	brevoEndpoint = "https://api.brevo.com/v3/smtp/email"
	brevoTimeout  = 10 * time.Second
	maxErrorBody  = 4 << 10
)

// Brevo sends transactional email through Brevo's v3 SMTP API.
type Brevo struct {
	APIKey      string
	FromAddress string
	FromName    string
	Endpoint    string
	Client      *http.Client
}

// NewBrevo builds a Brevo mailer. A nil client gets a 10 second timeout.
func NewBrevo(apiKey, fromAddress, fromName string, client *http.Client) *Brevo {
	if client == nil {
		client = &http.Client{Timeout: brevoTimeout}
	}
	return &Brevo{
		APIKey:      apiKey,
		FromAddress: fromAddress,
		FromName:    fromName,
		Endpoint:    brevoEndpoint,
		Client:      client,
	}
}

type brevoPayload struct {
	Sender      brevoContact   `json:"sender"`
	To          []brevoContact `json:"to"`
	Subject     string         `json:"subject"`
	TextContent string         `json:"textContent"`
	HTMLContent string         `json:"htmlContent,omitempty"`
}

type brevoContact struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// Send posts one transactional email. A non-2xx response is an error; the
// response body is truncated before it is included so logs stay small.
func (b *Brevo) Send(ctx context.Context, m Message) error {
	body, err := json.Marshal(brevoPayload{
		Sender:      brevoContact{Email: b.FromAddress, Name: b.FromName},
		To:          []brevoContact{{Email: m.To}},
		Subject:     m.Subject,
		TextContent: m.Text,
		HTMLContent: m.HTML,
	})
	if err != nil {
		return fmt.Errorf("brevo: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("brevo: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("api-key", b.APIKey)

	resp, err := b.Client.Do(req)
	if err != nil {
		return fmt.Errorf("brevo: send: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("brevo: status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// LogMailer is the development fallback: it writes the message (including the
// verification link) to the application log instead of sending email.
type LogMailer struct {
	Logger *slog.Logger
}

// Send logs the message. It never fails; production refuses to start without
// Brevo configured, so this adapter cannot be reached there by accident.
func (l *LogMailer) Send(ctx context.Context, m Message) error {
	logger := l.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.InfoContext(ctx, "development mailer: email not sent",
		"to", m.To,
		"subject", m.Subject,
		"text", m.Text,
	)
	return nil
}
