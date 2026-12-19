package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
)

var (
	// ErrDraftQueued means that a message that was made from the draft is queued
	// in the outbox, or is being sent.
	ErrDraftQueued = errors.New("the draft is in the outbox")
	// ErrDraftReplaced means that an update has replaced the draft that a message
	// was made from, so the outbox does not take the message.
	ErrDraftReplaced = errors.New("the draft was replaced by a new version")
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
	// Replaced is true when a new version takes the place of the draft (see
	// MarkDraftReplaced). PutDraft ignores it.
	Replaced bool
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
			pending_id = '', replaces = '', replaced = 0, created_at = excluded.created_at`,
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
		`SELECT message_id, origin, replaced, created_at FROM drafts
		WHERE tenant_id = ? AND account_id = ? AND ref = ?`,
		string(tenant), string(acct), ref).Scan(&row.MessageID, &row.Origin, &row.Replaced, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get draft: %w", err)
	}
	row.CreatedAt = time.UnixMilli(createdAt).UTC()
	return row, nil
}

// MarkDraftReplaced marks a draft as replaced, unless a message that was made from
// it is queued or is being sent. From then on, CreateOutbox and
// CreateOutboxSending take no message that was made from the draft.
//
// The check of the outbox and the mark are one statement, and so are the check of
// the mark and the insert in the outbox. So when an update and a send of the same
// draft run at the same time, only one of them goes on, also in two programs that
// use the same database file.
//
// It returns ErrDraftQueued when such a message is in the outbox, and ErrNotFound
// when the draft has no record. A draft that is marked already is no error.
func (s *Store) MarkDraftReplaced(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) error {
	if err := validateAccountIDs(tenant, acct); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE drafts SET replaced = 1
		WHERE tenant_id = ? AND account_id = ? AND ref = ? AND NOT EXISTS (
			SELECT 1 FROM outbox
			WHERE outbox.tenant_id = drafts.tenant_id AND outbox.account_id = drafts.account_id
				AND outbox.draft_ref = drafts.ref AND outbox.status IN (?, ?))`,
		string(tenant), string(acct), ref, outboxQueued, outboxSending)
	if err != nil {
		return fmt.Errorf("store: mark draft as replaced: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: mark draft as replaced: %w", err)
	}
	if n == 1 {
		return nil
	}
	// The statement changed nothing. Find out why, to give the right error.
	if _, err := s.GetDraft(ctx, tenant, acct, ref); err != nil {
		return err
	}
	return ErrDraftQueued
}

// UnmarkDraftReplaced takes the mark of MarkDraftReplaced away, for an update that
// saved no new version. It is no error when the draft has no record.
func (s *Store) UnmarkDraftReplaced(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) error {
	if err := validateAccountIDs(tenant, acct); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE drafts SET replaced = 0 WHERE tenant_id = ? AND account_id = ? AND ref = ?`,
		string(tenant), string(acct), ref); err != nil {
		return fmt.Errorf("store: unmark draft: %w", err)
	}
	return nil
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
