// Package activity writes the audit trail. Record is always called inside the
// same transaction as the mutation it describes, so a rolled-back change leaves
// no log entry.
package activity

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/db"
)

// EntityType matches the activity_entity enum.
type EntityType string

const (
	EntityProduct      EntityType = "product"
	EntityCategory     EntityType = "category"
	EntityOrganization EntityType = "organization"
	EntityMember       EntityType = "member"
	EntityMedia        EntityType = "media"
	EntityImport       EntityType = "import"
	EntityExport       EntityType = "export"
	// EntityBrand is wave 3 — brands. The enum value comes from migration 0010
	// (ALTER TYPE activity_entity ADD VALUE 'brand'), so this constant is unusable
	// against a database that has not applied it.
	EntityBrand EntityType = "brand"
)

// Action matches the activity_action enum.
type Action string

const (
	ActionCreated  Action = "created"
	ActionUpdated  Action = "updated"
	ActionDeleted  Action = "deleted"
	ActionArchived Action = "archived"
	ActionRestored Action = "restored"
	ActionImported Action = "imported"
	ActionExported Action = "exported"
)

// Change is one field-level before/after pair.
type Change struct {
	Old any `json:"old"`
	New any `json:"new"`
}

// Diff holds only the fields that actually changed. Values are rendered exactly
// as the API renders them (money as decimal strings). Never put secrets or full
// request bodies in here.
type Diff map[string]Change

// Entry is one pending log row, used by RecordBatch.
type Entry struct {
	EntityType EntityType
	EntityID   uuid.UUID
	Action     Action
	Diff       Diff
}

const insertSQL = `
insert into activity_logs (organization_id, user_id, entity_type, entity_id, action, diff,
                           impersonated_by_admin_id, impersonated_by_email)
values (app_current_org(), $1, $2, $3, $4, $5, $6, $7)`

// actor resolves who the row is attributed to. Attribution is read from the
// CONTEXT, not from an argument and not from a request field, so there is no
// public API by which a caller can suppress it (docs/05 §7).
//
// During impersonation user_id is NULL — the column is already nullable — so an
// impersonated write can never be mis-attributed to a tenant user, and the
// tenant's own activity log says exactly who acted inside their account.
func actor(ctx context.Context) (userArg, adminArg, emailArg any) {
	if imp, ok := db.ImpersonationFrom(ctx); ok {
		return nil, imp.AdminID, imp.Email
	}
	if userID, ok := db.UserFrom(ctx); ok {
		userArg = userID
	}
	return userArg, nil, nil
}

// Record inserts one activity_logs row inside the caller's transaction.
// organization_id comes from the RLS session variable; user_id from the
// context (nil for system actions). Pass a nil diff for created/deleted.
func Record(ctx context.Context, tx pgx.Tx, entityType EntityType, entityID uuid.UUID, action Action, diff Diff) error {
	userArg, adminArg, emailArg := actor(ctx)
	var diffArg any
	if len(diff) > 0 {
		diffArg = diff
	}
	if _, err := tx.Exec(ctx, insertSQL, userArg, string(entityType), entityID, string(action), diffArg,
		adminArg, emailArg); err != nil {
		return fmt.Errorf("activity: record %s %s: %w", entityType, action, err)
	}
	return nil
}

// RecordBatch inserts many rows with one multi-row INSERT. Used by the importer
// and bulk paths.
func RecordBatch(ctx context.Context, tx pgx.Tx, entries []Entry) error {
	if len(entries) == 0 {
		return nil
	}
	userArg, adminArg, emailArg := actor(ctx)

	rows := make([][]any, 0, len(entries))
	for _, e := range entries {
		var diffArg any
		if len(e.Diff) > 0 {
			diffArg = e.Diff
		}
		rows = append(rows, []any{userArg, string(e.EntityType), e.EntityID, string(e.Action), diffArg,
			adminArg, emailArg})
	}

	batch := &pgx.Batch{}
	for _, args := range rows {
		batch.Queue(insertSQL, args...)
	}
	results := tx.SendBatch(ctx, batch)
	for range rows {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("activity: record batch: %w", err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("activity: record batch: %w", err)
	}
	return nil
}
