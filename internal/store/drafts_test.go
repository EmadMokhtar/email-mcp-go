package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
)

// testDraft returns the record of a draft that the agent saved.
func testDraft(tenant account.TenantID, acct account.AccountID, ref string) *DraftRow {
	return &DraftRow{
		Tenant: tenant, Account: acct, Ref: ref, MessageID: "<m1@example.com>",
		Origin: DraftOriginAgent, CreatedAt: testNow,
	}
}

func TestDraftRecordRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	tenant, acct := newPendingAccount(t, s, "a1")

	_, err := s.GetDraft(ctx, tenant, acct, "r1")
	require.ErrorIs(t, err, ErrNotFound)

	want := testDraft(tenant, acct, "r1")
	require.NoError(t, s.PutDraft(ctx, want))
	got, err := s.GetDraft(ctx, tenant, acct, "r1")
	require.NoError(t, err)
	require.True(t, want.CreatedAt.Equal(got.CreatedAt))
	got.CreatedAt = want.CreatedAt
	require.Equal(t, want, got)

	want.Origin, want.MessageID = DraftOriginUser, "<m2@example.com>"
	require.NoError(t, s.PutDraft(ctx, want), "a second put replaces the row")
	got, err = s.GetDraft(ctx, tenant, acct, "r1")
	require.NoError(t, err)
	require.Equal(t, DraftOriginUser, got.Origin)
	require.Equal(t, "<m2@example.com>", got.MessageID)

	require.NoError(t, s.DeleteDraft(ctx, tenant, acct, "r1"))
	require.NoError(t, s.DeleteDraft(ctx, tenant, acct, "r1"), "no row is no error")
	_, err = s.GetDraft(ctx, tenant, acct, "r1")
	require.ErrorIs(t, err, ErrNotFound)
}

// A ref of one account must not say anything about a draft of another account,
// or an agent could change a draft that the user wrote there.
func TestDraftRecordIsPerAccountAndTenant(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	tenant, acct := newPendingAccount(t, s, "a1")
	_, other := newPendingAccount(t, s, "a2")
	ensureTestTenant(t, s, "t2")
	require.NoError(t, s.CreateAccount(ctx, testAccount("t2", "a1", testNow)))
	require.NoError(t, s.PutDraft(ctx, testDraft(tenant, acct, "r1")))

	_, err := s.GetDraft(ctx, tenant, other, "r1")
	require.ErrorIs(t, err, ErrNotFound, "another account of the tenant")
	_, err = s.GetDraft(ctx, "t2", "a1", "r1")
	require.ErrorIs(t, err, ErrNotFound, "the same account id in another tenant")

	require.NoError(t, s.DeleteDraft(ctx, tenant, other, "r1"))
	require.NoError(t, s.DeleteDraft(ctx, "t2", "a1", "r1"))
	_, err = s.GetDraft(ctx, tenant, acct, "r1")
	require.NoError(t, err, "the deletes of the others leave the row")
}

func TestDeletingAnAccountDeletesItsDrafts(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	tenant, acct := newPendingAccount(t, s, "a1")
	require.NoError(t, s.PutDraft(ctx, testDraft(tenant, acct, "r1")))

	require.NoError(t, s.DeleteAccount(ctx, tenant, acct))

	var rows int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM drafts`).Scan(&rows))
	require.Zero(t, rows)
}

func TestDraftRecordRefusesBadInput(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	tenant, acct := newPendingAccount(t, s, "a1")

	for name, change := range map[string]func(*DraftRow){
		"no ref":         func(r *DraftRow) { r.Ref = "" },
		"no message id":  func(r *DraftRow) { r.MessageID = "" },
		"unknown origin": func(r *DraftRow) { r.Origin = "other" },
		"no account":     func(r *DraftRow) { r.Account = "a9" },
		"empty tenant":   func(r *DraftRow) { r.Tenant = "" },
	} {
		t.Run(name, func(t *testing.T) {
			row := testDraft(tenant, acct, "r1")
			change(row)
			require.Error(t, s.PutDraft(ctx, row))
		})
	}
	var rows int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM drafts`).Scan(&rows))
	require.Zero(t, rows)
}
