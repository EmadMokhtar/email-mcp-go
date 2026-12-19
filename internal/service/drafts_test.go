package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/EmadMokhtar/email-mcp-go/internal/audit"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/mail"
	"github.com/EmadMokhtar/email-mcp-go/internal/store"
)

func TestDraftsNeedLevel3(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailOrganize))

	_, err := env.svc.CreateDraft(env.ctx(), a.ID, mail.Compose{To: []string{"bob@example.com"}, Body: "x"})
	var perm *PermissionError
	require.ErrorAs(t, err, &perm)
	require.Equal(t, account.MailDraft, perm.Decision.Required)

	require.ErrorAs(t, env.svc.DiscardDraft(env.ctx(), a.ID, "d1"), &perm)
	require.Empty(t, env.backend.saved)
	require.Empty(t, env.backend.discarded)
}

func TestCreateAndDiscardDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ctx := env.ctx()

	ref, err := env.svc.CreateDraft(ctx, a.ID, mail.Compose{
		To: []string{"bob@example.com"}, Bcc: []string{"carol@example.com"}, Subject: "Plan", Body: "Draft text",
	})
	require.NoError(t, err)
	require.Equal(t, mail.Ref("draft-1"), ref)
	require.Len(t, env.backend.saved, 1)
	saved := env.backend.saved[0]
	require.Equal(t, "me@example.com", saved.From)
	require.Contains(t, string(saved.Data), "Bcc: carol@example.com", "a draft keeps its Bcc header")
	requireEntry(t, env.lastEntry(), "create_draft", audit.OutcomeOK, "")

	require.NoError(t, env.svc.DiscardDraft(ctx, a.ID, ref))
	require.Equal(t, []mail.Ref{ref}, env.backend.discarded)
	requireEntry(t, env.lastEntry(), "discard_draft", audit.OutcomeOK, "")
}

// The record is what later allows update_draft to change the draft.
func TestCreateDraftRecordsTheDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))

	ref, err := env.svc.CreateDraft(env.ctx(), a.ID, mail.Compose{Subject: "Plan", Body: "Text"})
	require.NoError(t, err)

	row, err := env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
	require.NoError(t, err)
	require.Equal(t, store.DraftOriginAgent, row.Origin)
	require.Regexp(t, `^<[0-9a-f]{32}@example\.com>$`, row.MessageID)
	require.Contains(t, string(env.backend.saved[0].Data), "Message-Id: "+row.MessageID)
	require.True(t, testStart.Equal(row.CreatedAt))

	require.NoError(t, env.svc.DiscardDraft(env.ctx(), a.ID, ref))
	_, err = env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
	require.ErrorIs(t, err, store.ErrNotFound, "the draft is gone, so its record goes too")
}

func TestDiscardDraftKeepsTheRecordWhenItFails(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref, err := env.svc.CreateDraft(env.ctx(), a.ID, mail.Compose{Subject: "Plan", Body: "Text"})
	require.NoError(t, err)
	env.backend.setErr("DiscardDraft", mail.ErrUnsupported)

	require.ErrorIs(t, env.svc.DiscardDraft(env.ctx(), a.ID, ref), mail.ErrUnsupported)

	_, err = env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
	require.NoError(t, err)
}

// The mail server has the draft already. An error would make the agent save it
// again. Without its record, the draft counts as the user's.
func TestCreateDraftWorksWithoutTheRecord(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	_, err := env.f.rawDB().Exec(`DROP TABLE drafts`)
	require.NoError(t, err)

	ref, err := env.svc.CreateDraft(env.ctx(), a.ID, mail.Compose{Subject: "Plan", Body: "Text"})

	require.NoError(t, err)
	require.Equal(t, mail.Ref("draft-1"), ref)
	requireEntry(t, env.lastEntry(), "create_draft", audit.OutcomeOK, "")
	require.Contains(t, env.logs.String(), "draft_record_failed")
	require.NotContains(t, env.logs.String(), "draft-1", "the log never has the ref")

	require.NoError(t, env.svc.DiscardDraft(env.ctx(), a.ID, ref))
	require.Contains(t, env.logs.String(), "draft_forget_failed")
	require.NotContains(t, env.logs.String(), "draft-1", "the log never has the ref")
}
