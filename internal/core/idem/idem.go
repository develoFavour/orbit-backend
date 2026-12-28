// Package idem implements Postgres-authoritative idempotency keys (Q-03,
// design §8.4).
//
// The key and the effect are written in the same transaction. A retry with the
// same tenant, key and request hash returns the stored response; the same key
// with a different request is a 409. Redis may cache this later, but it never
// replaces the table.
package idem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/develoFavour/orbit-backend/internal/httpx"
)

const (
	maxKeyLen = 255
	maxBody   = 1 << 20 // 1 MiB, same limit as httpx.DecodeJSON
)

// Recorder carries one request's idempotency key and the response to replay.
// A Recorder with no key is inert, so handlers can use it unconditionally.
type Recorder struct {
	key         string
	requestHash []byte
	status      int
	replayed    bool
	body        []byte
}

// FromRequest reads an optional Idempotency-Key and hashes method + target +
// body. It restores the body so the handler can decode it afterwards.
func FromRequest(r *http.Request, status int) (*Recorder, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) > maxKeyLen || !utf8.ValidString(key) {
		return nil, httpx.E(http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY",
			"Idempotency-Key must be at most 255 bytes of UTF-8")
	}
	for _, c := range key {
		if c < 0x20 || c == 0x7f {
			return nil, httpx.E(http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY",
				"Idempotency-Key must not contain control characters")
		}
	}

	rec := &Recorder{status: status}
	if key == "" {
		return rec, nil
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, httpx.E(http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body exceeds 1 MiB")
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	h := sha256.New()
	h.Write([]byte(r.Method))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.RequestURI()))
	h.Write([]byte{0})
	h.Write(body)
	rec.key = key
	rec.requestHash = h.Sum(nil)
	return rec, nil
}

// Active reports whether the request carried a key.
func (r *Recorder) Active() bool { return r != nil && r.key != "" }

// Replayed reports that Begin found a completed prior response.
func (r *Recorder) Replayed() bool { return r != nil && r.replayed }

// Response is the stored JSON body, valid only after Replayed.
func (r *Recorder) Response() []byte { return r.body }

// Status is the stored response status, valid only after Replayed.
func (r *Recorder) Status() int { return r.status }

// SetStatus changes the status recorded for a fresh (non-replayed) response.
// It exists for endpoints whose success status depends on the outcome, such
// as an idempotent accept that returns 201 the first time and 200 on repeat.
func (r *Recorder) SetStatus(status int) {
	if r != nil && !r.replayed {
		r.status = status
	}
}

// WriteReplay writes the stored response verbatim.
func (r *Recorder) WriteReplay(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

// Begin claims the key inside tx, or loads a prior completed response.
//
// A concurrent retry blocks on the unique key until the first transaction
// commits, then reads its response. If the first transaction rolled back, the
// second inserts and performs the effect itself. Call Begin before the effect.
func (r *Recorder) Begin(ctx context.Context, tx pgx.Tx, tenantID string) error {
	if !r.Active() {
		return nil
	}

	var storedHash []byte
	err := tx.QueryRow(ctx, `
		INSERT INTO core.idempotency_keys (tenant_id, key, request_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, key) DO NOTHING
		RETURNING request_hash`, tenantID, r.key, r.requestHash,
	).Scan(&storedHash)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	var (
		status *int
		body   []byte
	)
	if err := tx.QueryRow(ctx, `
		SELECT request_hash, status_code, response_body
		  FROM core.idempotency_keys
		 WHERE tenant_id = $1 AND key = $2
		   FOR UPDATE`, tenantID, r.key,
	).Scan(&storedHash, &status, &body); err != nil {
		return err
	}
	if !bytes.Equal(storedHash, r.requestHash) {
		return httpx.E(http.StatusConflict, "IDEMPOTENCY_KEY_REUSED",
			"this Idempotency-Key was already used for a different request")
	}
	if status == nil || body == nil {
		// The claim exists but no response was stored. The transaction that
		// created it should still be in flight or have rolled back; ask the
		// client to retry rather than running the effect twice.
		return httpx.E(http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS",
			"this Idempotency-Key is still being processed; retry shortly")
	}
	r.replayed = true
	r.status = *status
	r.body = body
	return nil
}

// Record stores the JSON response against the claimed key. It must run in the
// same transaction as the effect, after Begin.
func (r *Recorder) Record(ctx context.Context, tx pgx.Tx, tenantID string, response any) error {
	if !r.Active() || r.replayed {
		return nil
	}
	body, err := json.Marshal(response)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE core.idempotency_keys
		   SET status_code = $3, response_body = $4
		 WHERE tenant_id = $1 AND key = $2`, tenantID, r.key, r.status, body)
	return err
}
