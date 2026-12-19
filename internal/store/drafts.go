package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
)

// DraftOrigin says who wrote the text of a draft.
type DraftOrigin string

// The origins of a draft. A draft without a record is the user's.
const (
	// DraftOriginAgent is a draft that the agent wrote.
	DraftOriginAgent DraftOrigin = "agent"
	// DraftOriginUser is a draft that email-mcp saved with text that the user
	// wrote.
	DraftOriginUser DraftOrigin = "user"
)

// DraftRow is the record of one draft that email-mcp saved (see migration 0014).
type DraftRow struct {
	Tenant  account.TenantID
	Account account.AccountID
	// Ref is the reference of the draft.
	Ref string
	// MessageID is the Message-ID of the draft, with angle brackets.
	MessageID string
	Origin    DraftOrigin
	// CreatedAt is the time of the save. The store keeps whole milliseconds.
	CreatedAt time.Time
}

// PutDraft records a draft. It replaces the record of the same ref. The ref and
// the Message-ID must not be empty. It fails if the tenant has no account with
// this id.
func (s *Store) PutDraft(ctx context.Context, row *DraftRow) error {
	if err := validateAccountIDs(row.Tenant, row.Account); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO drafts (tenant_id, account_id, ref, message_id, origin, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, account_id, ref) DO UPDATE SET
			message_id = excluded.message_id, origin = excluded.origin,
			pending_id = '', replaces = '', created_at = excluded.created_at`,
		string(row.Tenant), string(row.Account), row.Ref, row.MessageID, string(row.Origin),
		row.CreatedAt.UnixMilli()); err != nil {
		return fmt.Errorf("store: put draft: %w", err)
	}
	return nil
}

// GetDraft returns the record of a draft. It returns ErrNotFound when the
// account has none with this ref: the draft is then the user's.
func (s *Store) GetDraft(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) (*DraftRow, error) {
	if err := validateAccountIDs(tenant, acct); err != nil {
		return nil, err
	}
	row := &DraftRow{Tenant: tenant, Account: acct, Ref: ref}
	var createdAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT message_id, origin, created_at FROM drafts
		WHERE tenant_id = ? AND account_id = ? AND ref = ?`,
		string(tenant), string(acct), ref).Scan(&row.MessageID, &row.Origin, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get draft: %w", err)
	}
	row.CreatedAt = time.UnixMilli(createdAt).UTC()
	return row, nil
}

// DeleteDraft deletes the record of a draft. It is no error when there is none.
func (s *Store) DeleteDraft(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) error {
	if err := validateAccountIDs(tenant, acct); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM drafts WHERE tenant_id = ? AND account_id = ? AND ref = ?`,
		string(tenant), string(acct), ref); err != nil {
		return fmt.Errorf("store: delete draft: %w", err)
	}
	return nil
}
