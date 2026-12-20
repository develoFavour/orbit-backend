// Package audit writes the append-only audit log. Every state change in Core
// goes through Write in the same transaction as the change itself.
package audit

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Event is one audit row. TenantID is empty for platform-level actions.
type Event struct {
	TenantID      string
	ActorType     string
	ActorID       string
	Action        string
	SubjectType   string
	SubjectID     string
	Before        any
	After         any
	CorrelationID string
}

// Write appends one row to core.audit_events inside tx.
func Write(ctx context.Context, tx pgx.Tx, e Event) error {
	before, err := marshalNullable(e.Before)
	if err != nil {
		return fmt.Errorf("marshal audit before: %w", err)
	}
	after, err := marshalNullable(e.After)
	if err != nil {
		return fmt.Errorf("marshal audit after: %w", err)
	}

	var tenantID, actorID *string
	if e.TenantID != "" {
		tenantID = &e.TenantID
	}
	if e.ActorID != "" {
		actorID = &e.ActorID
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO core.audit_events
		    (tenant_id, actor_type, actor_id, action, subject_type, subject_id,
		     before, after, correlation_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9)`,
		tenantID, e.ActorType, actorID, e.Action, e.SubjectType, e.SubjectID,
		before, after, e.CorrelationID,
	)
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

func marshalNullable(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}
