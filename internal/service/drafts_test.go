package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
	_, err = env.svc.UpdateDraft(env.ctx(), a.ID, "d1", DraftUpdate{Message: mail.Compose{Body: "x"}})
	require.ErrorAs(t, err, &perm)
	require.Equal(t, account.MailDraft, perm.Decision.Required)
	require.Zero(t, env.backend.getCalls, "a refused call does not read the mailbox")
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

// ---------------------------------------------------------------- update

// agentDraft saves a draft with CreateDraft, and makes the backend return it, as
// the mail server would. change edits the message that the backend returns.
func (e *writeEnv) agentDraft(a *account.Account, c mail.Compose, change ...func(*mail.Message)) mail.Ref {
	e.t.Helper()
	ref, err := e.svc.CreateDraft(e.ctx(), a.ID, c)
	require.NoError(e.t, err)
	m := &mail.Message{
		Summary:   mail.Summary{Ref: ref, Draft: true, Subject: c.Subject},
		MessageID: rawMessageID(e.backend.saved[len(e.backend.saved)-1].Data),
		HasHTML:   c.HTMLBody != "",
		Text:      c.Body,
	}
	for _, v := range c.To {
		m.To = append(m.To, mail.Address{Email: v})
	}
	for _, v := range c.Cc {
		m.Cc = append(m.Cc, mail.Address{Email: v})
	}
	for _, v := range c.Bcc {
		m.Bcc = append(m.Bcc, mail.Address{Email: v})
	}
	for _, f := range change {
		f(m)
	}
	e.backend.originals[ref] = m
	return ref
}

// requireOrigin checks the record of a draft. An empty origin means that there
// must be no record.
func (e *writeEnv) requireOrigin(a *account.Account, ref mail.Ref, origin store.DraftOrigin) {
	e.t.Helper()
	row, err := e.f.store.GetDraft(e.ctx(), e.f.tenant, a.ID, string(ref))
	if origin == "" {
		require.ErrorIs(e.t, err, store.ErrNotFound)
		return
	}
	require.NoError(e.t, err)
	require.Equal(e.t, origin, row.Origin)
}

// requireReplaced checks the mark that stops a send of the old text.
func (e *writeEnv) requireReplaced(a *account.Account, ref mail.Ref, want bool) {
	e.t.Helper()
	row, err := e.f.store.GetDraft(e.ctx(), e.f.tenant, a.ID, string(ref))
	require.NoError(e.t, err)
	require.Equal(e.t, want, row.Replaced)
}

// withAttachment makes the backend return one attachment of the given size, and
// lists it in the message.
func (e *writeEnv) withAttachment(name string, size int) func(*mail.Message) {
	info := mail.AttachmentInfo{ID: "2", Filename: name, ContentType: "application/pdf", Size: int64(size)}
	e.backend.attachments[info.ID] = &mail.Attachment{AttachmentInfo: info, Data: make([]byte, size)}
	return func(m *mail.Message) { m.Attachments = []mail.AttachmentInfo{info} }
}

// queueDraft puts a send of the saved draft in the outbox, in its undo window, and
// returns the id of the send.
func (e *writeEnv) queueDraft(a *account.Account, ref mail.Ref) string {
	e.t.Helper()
	msg := &mail.RawMessage{From: "me@example.com", Recipients: []string{"bob@example.com"}, Data: []byte("Subject: Plan\r\n\r\nOld")}
	item, err := e.outbox.Enqueue(e.ctx(), e.f.tenant, a.ID, msg, time.Minute, ref)
	require.NoError(e.t, err)
	return item.ID
}

// The outbox holds the old text. After an update, that text would still go out,
// and the new version would stay in the Drafts folder as if it was never sent.
func TestUpdateDraftWorksAfterTheSendIsCancelled(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailSend))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	update := DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}}
	sendID := env.queueDraft(a, ref)
	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, update)
	require.ErrorIs(t, err, ErrDraftQueued)

	require.NoError(t, env.svc.CancelSend(env.ctx(), a.ID, sendID))

	res, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, update)
	require.NoError(t, err)
	require.Equal(t, mail.Ref("draft-2"), res.Ref)
}

// A send can reach the outbox while the update runs. The old text then goes out,
// so the update must not go on.
func TestUpdateDraftSeesASendThatStartsDuringTheUpdate(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailSend))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	// The check of the folders is one of the last steps before the save.
	env.backend.onListFolders = func() { env.queueDraft(a, ref) }

	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.ErrorIs(t, err, ErrDraftQueued)
	require.Len(t, env.backend.saved, 1, "nothing was saved")
	require.Empty(t, env.backend.discarded, "the old draft stays")
}

// The other order: the send read the old text before the update, and it reaches
// the outbox after the update has started to replace the draft.
func TestAReplacedDraftCannotReachTheOutbox(t *testing.T) {
	for _, moment := range []string{"save", "discard", "after"} {
		t.Run(moment, func(t *testing.T) {
			env := newWriteEnv(t)
			a := env.account(level(account.MailSend))
			ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
			var sendErr error
			send := func() {
				msg := &mail.RawMessage{From: "me@example.com", Recipients: []string{"bob@example.com"}, Data: []byte("Subject: Plan\r\n\r\nOld")}
				_, sendErr = env.outbox.Enqueue(env.ctx(), env.f.tenant, a.ID, msg, time.Minute, ref)
			}
			switch moment {
			case "save":
				env.backend.onSave = send
			case "discard":
				env.backend.onDiscard = send
			}

			_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})
			if moment == "after" {
				send()
			}

			require.NoError(t, err)
			require.ErrorIs(t, sendErr, store.ErrDraftReplaced)
			items, err := env.outbox.ListQueued(env.ctx(), env.f.tenant, 10)
			require.NoError(t, err)
			require.Empty(t, items)
		})
	}
}

// The old version can still be in the Drafts folder, when its move to Trash did
// not work. The user is not asked about a send that cannot go out.
func TestSendRefusesAReplacedDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailSend))
	ref := env.agentDraft(a, mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Old"})
	env.backend.raws[ref] = env.backend.saved[0].Data
	env.backend.setErr("DiscardDraft", errors.New("no"))
	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})
	require.ErrorIs(t, err, mail.ErrPartial)

	res, ask, err := env.svc.Send(env.ctx(), a.ID, nil, &ref, ConfirmInBand, nil)

	require.ErrorIs(t, err, ErrDraftReplaced)
	require.Nil(t, res)
	require.Nil(t, ask, "the user is not asked")
	requireEntry(t, env.lastEntry(), "send_message", audit.OutcomeRefused, "draft_replaced")
}

// The client can cancel the call at any moment. The mail server may have the new
// version by then, so the update goes on to the end, and one version is left.
func TestUpdateDraftFinishesAfterACancel(t *testing.T) {
	for _, moment := range []string{"save", "discard"} {
		t.Run(moment, func(t *testing.T) {
			env := newWriteEnv(t)
			a := env.account(level(account.MailDraft))
			ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
			ctx, cancel := context.WithCancel(env.ctx())
			defer cancel()
			if moment == "save" {
				env.backend.onSave = cancel
			} else {
				env.backend.onDiscard = cancel
			}

			res, err := env.svc.UpdateDraft(ctx, a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

			require.NoError(t, err)
			require.Equal(t, mail.Ref("draft-2"), res.Ref)
			require.Equal(t, []mail.Ref{ref}, env.backend.discarded)
			env.requireOrigin(a, "draft-2", store.DraftOriginAgent)
			requireEntry(t, env.lastEntry(), "update_draft", audit.OutcomeOK, "no_confirmation")
		})
	}
}

// A call that is cancelled before the swap changes nothing.
func TestUpdateDraftStopsBeforeTheSwap(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	ctx, cancel := context.WithCancel(env.ctx())
	defer cancel()
	env.backend.onListFolders = cancel

	_, err := env.svc.UpdateDraft(ctx, a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, env.backend.saved, 1, "nothing was saved")
	env.requireReplaced(a, ref, false)
}

func TestUpdateDraftReplacesTheDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	old := env.agentDraft(a, mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Hi [NAME]"},
		func(m *mail.Message) { m.InReplyTo, m.References = "<m1@example.com>", []string{"<m1@example.com>"} })

	res, err := env.svc.UpdateDraft(env.ctx(), a.ID, old, DraftUpdate{
		Message: mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Hi Bob"},
	})

	require.NoError(t, err)
	require.Equal(t, &DraftUpdateResult{Status: "done", Ref: "draft-2", Dropped: []string{}}, res)
	require.Len(t, env.backend.saved, 2)
	require.Contains(t, string(env.backend.saved[1].Data), "Hi Bob")
	require.Contains(t, string(env.backend.saved[1].Data), "In-Reply-To: <m1@example.com>")
	require.Equal(t, "me@example.com", env.backend.saved[1].From)
	require.Equal(t, []mail.Ref{old}, env.backend.discarded)
	requireEntry(t, env.lastEntry(), "update_draft", audit.OutcomeOK, "no_confirmation")
	env.requireReplaced(a, old, true)
	env.requireOrigin(a, "draft-2", store.DraftOriginAgent)
}

// The agent changes the same draft again and again, and there is always one.
func TestUpdateDraftCanBeRepeated(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "1"})

	for _, body := range []string{"2", "3"} {
		res, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: body}})
		require.NoError(t, err)
		env.backend.originals[res.Ref] = &mail.Message{
			Summary:   mail.Summary{Ref: res.Ref, Draft: true, Subject: "Plan"},
			MessageID: rawMessageID(env.backend.saved[len(env.backend.saved)-1].Data),
		}
		ref = res.Ref
	}
	require.Equal(t, []mail.Ref{"draft-1", "draft-2"}, env.backend.discarded)
	env.requireOrigin(a, "draft-3", store.DraftOriginAgent)
}

// Every refusal comes before anything is saved, so the user never finds a second
// copy after one.
func TestUpdateDraftRefusals(t *testing.T) {
	newText := DraftUpdate{Message: mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "New"}}
	with := func(change func(*DraftUpdate)) DraftUpdate {
		u := newText
		change(&u)
		return u
	}
	const mib = 1 << 20
	for _, tc := range []struct {
		name   string
		setup  func(env *writeEnv, a *account.Account, ref mail.Ref)
		update DraftUpdate
		want   error
		detail string
		// origin is the origin of the draft after the call.
		origin store.DraftOrigin
	}{
		{"not a draft", func(env *writeEnv, _ *account.Account, ref mail.Ref) {
			env.backend.originals[ref].Draft = false
		}, newText, ErrNotADraft, "invalid_request", store.DraftOriginAgent},
		{"no record", func(env *writeEnv, a *account.Account, ref mail.Ref) {
			require.NoError(env.t, env.f.store.DeleteDraft(env.ctx(), env.f.tenant, a.ID, string(ref)))
		}, newText, ErrUserDraft, "user_draft", ""},
		{"the origin is the user", func(env *writeEnv, a *account.Account, ref mail.Ref) {
			row, err := env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
			require.NoError(env.t, err)
			row.Origin = store.DraftOriginUser
			require.NoError(env.t, env.f.store.PutDraft(env.ctx(), row))
		}, newText, ErrUserDraft, "user_draft", store.DraftOriginUser},
		{"another message under the same ref", func(env *writeEnv, _ *account.Account, ref mail.Ref) {
			env.backend.originals[ref].MessageID = "<other@example.com>"
		}, newText, ErrUserDraft, "user_draft", store.DraftOriginAgent},
		{"a message without a Message-ID", func(env *writeEnv, _ *account.Account, ref mail.Ref) {
			env.backend.originals[ref].MessageID = ""
		}, newText, ErrUserDraft, "user_draft", store.DraftOriginAgent},
		{"the draft is gone", func(env *writeEnv, _ *account.Account, ref mail.Ref) {
			delete(env.backend.originals, ref)
		}, newText, mail.ErrNotFound, "not_found", ""},
		{"the ref is stale", func(env *writeEnv, _ *account.Account, _ mail.Ref) {
			env.backend.setErr("GetMessage", mail.ErrRefStale)
		}, newText, mail.ErrRefStale, "stale_ref", ""},
		{"no Trash folder", func(env *writeEnv, _ *account.Account, _ mail.Ref) {
			env.backend.folders = slices.DeleteFunc(env.backend.folders, func(f mail.Folder) bool { return f.Alias == mail.AliasTrash })
		}, newText, ErrNoTrashFolder, "no_trash_folder", store.DraftOriginAgent},
		{"the attachments are too large together", func(env *writeEnv, _ *account.Account, ref mail.Ref) {
			env.withAttachment("plan.pdf", 6*mib)(env.backend.originals[ref])
		}, with(func(u *DraftUpdate) {
			u.KeepAttachments = true
			u.Message.Attachments = []mail.OutgoingAttachment{{Filename: "b.bin", Data: make([]byte, 5*mib)}}
		}), mail.ErrTooLarge, "too_large", store.DraftOriginAgent},
		{"both bodies", nil, with(func(u *DraftUpdate) { u.Message.HTMLBody = "<p>Other</p>" }),
			ErrBodyAndHTML, "invalid_request", store.DraftOriginAgent},
		{"no body", nil, with(func(u *DraftUpdate) { u.Message.Body = "" }),
			ErrNoBody, "invalid_request", store.DraftOriginAgent},
		{"only white space", nil, with(func(u *DraftUpdate) { u.Message.Body = " \n\t" }),
			ErrNoBody, "invalid_request", store.DraftOriginAgent},
		{"the draft waits in the outbox", func(env *writeEnv, a *account.Account, ref mail.Ref) {
			env.queueDraft(a, ref)
		}, newText, ErrDraftQueued, "draft_queued", store.DraftOriginAgent},
		{"a reply", nil, with(func(u *DraftUpdate) { u.Message.ReplyTo = &mail.ReplyRef{Ref: "r1"} }),
			ErrInvalidRequest, "invalid_request", store.DraftOriginAgent},
		{"a forward", nil, with(func(u *DraftUpdate) { u.Message.ForwardOf = new(mail.Ref("r1")) }),
			ErrInvalidRequest, "invalid_request", store.DraftOriginAgent},
		{"an address with a hidden character", nil, with(func(u *DraftUpdate) { u.Message.To = []string{"bob\u3164@example.com"} }),
			ErrHiddenAddress, "hidden_address", store.DraftOriginAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWriteEnv(t)
			a := env.account(level(account.MailDraft))
			ref := env.agentDraft(a, mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Old"})
			if tc.setup != nil {
				tc.setup(env, a, ref)
			}

			res, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, tc.update)

			require.ErrorIs(t, err, tc.want)
			require.Nil(t, res)
			require.NotEqual(t, audit.OutcomeOK, env.lastEntry().Outcome)
			requireEntry(t, env.lastEntry(), "update_draft", env.lastEntry().Outcome, tc.detail)
			require.Len(t, env.backend.saved, 1, "nothing was saved")
			require.Empty(t, env.backend.discarded, "the old draft stays")
			env.requireOrigin(a, ref, tc.origin)
		})
	}
}

// A field that the agent forgets is gone, so the result says which one.
func TestUpdateDraftSaysWhatWasDropped(t *testing.T) {
	bob, carol := []string{"bob@example.com"}, []string{"carol@example.com"}
	long := "Hi [NAME],\n\n" + strings.Repeat("One more line of the plan.\n", 20) + "\nThe last line has the date and the place, and it is the one that the reader needs most of all.\n"
	file := []mail.OutgoingAttachment{{Filename: "plan.pdf", ContentType: "application/pdf", Data: []byte("new")}}
	for _, tc := range []struct {
		name       string
		old        mail.Compose
		attachment bool
		update     DraftUpdate
		want       []string
	}{
		{"only a new body", mail.Compose{To: bob, Cc: carol, Subject: "Plan", Body: "x"}, false,
			DraftUpdate{Message: mail.Compose{Body: "y"}}, []string{"to", "cc", "subject"}},
		{"the bcc", mail.Compose{To: bob, Bcc: carol, Subject: "Plan", Body: "x"}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "y"}}, []string{"bcc"}},
		{"the same bcc in another spelling", mail.Compose{To: bob, Bcc: carol, Subject: "Plan", Body: "x"}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Bcc: []string{"Carol <CAROL@example.com>"}, Subject: "Plan", Body: "y"}}, []string{}},
		{"the bcc moved to cc", mail.Compose{To: bob, Bcc: carol, Subject: "Plan", Body: "x"}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Cc: carol, Subject: "Plan", Body: "y"}}, []string{}},
		{"the formatting", mail.Compose{To: bob, Subject: "Plan", HTMLBody: "<p>x</p>"}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "y"}}, []string{"formatting"}},
		{"new formatting", mail.Compose{To: bob, Subject: "Plan", HTMLBody: "<p>x</p>"}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", HTMLBody: "<p>y</p>"}}, []string{}},
		{"the attachment", mail.Compose{To: bob, Subject: "Plan", Body: "x"}, true,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "y"}}, []string{"attachments"}},
		{"the attachment is sent again", mail.Compose{To: bob, Subject: "Plan", Body: "x"}, true,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "y", Attachments: file}}, []string{}},
		{"the attachment is kept", mail.Compose{To: bob, Subject: "Plan", Body: "x"}, true,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "y"}, KeepAttachments: true}, []string{}},
		{"the end of the text", mail.Compose{To: bob, Subject: "Plan", Body: long}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "Hi Bob" + long[10:200]}}, []string{"text"}},
		{"a placeholder in a long text", mail.Compose{To: bob, Subject: "Plan", Body: long}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "Hi Bob" + long[10:]}}, []string{}},
		{"a shorter text with the same end and other line breaks", mail.Compose{To: bob, Subject: "Plan", Body: long}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: "Hi Bob,\r\n\r\n" + strings.ReplaceAll(long[200:], " ", "\r\n")}}, []string{}},
		{"a longer text", mail.Compose{To: bob, Subject: "Plan", Body: long}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", Body: strings.Repeat("Another plan. ", 100)}}, []string{}},
		{"the end of the text, now with formatting", mail.Compose{To: bob, Subject: "Plan", Body: long}, false,
			DraftUpdate{Message: mail.Compose{To: bob, Subject: "Plan", HTMLBody: "<p>Hi Bob</p>"}}, []string{"text"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWriteEnv(t)
			a := env.account(level(account.MailDraft))
			var change []func(*mail.Message)
			if tc.attachment {
				change = append(change, env.withAttachment("plan.pdf", 10))
			}
			ref := env.agentDraft(a, tc.old, change...)

			res, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, tc.update)

			require.NoError(t, err)
			require.Equal(t, tc.want, res.Dropped)
			if tc.update.KeepAttachments {
				require.Contains(t, string(env.backend.saved[1].Data), "plan.pdf")
			}
		})
	}
}

func TestUpdateDraftKeepsTheOldDraftWhenTheSaveFails(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	env.backend.setErr("SaveDraft", errors.New("no"))

	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.Error(t, err)
	require.Empty(t, env.backend.discarded)
	env.requireOrigin(a, ref, store.DraftOriginAgent)
	env.requireReplaced(a, ref, false)
}

// The server can have the new version when the save gives an error. The old text
// must then not go out next to it.
func TestUpdateDraftKeepsTheMarkWhenTheSaveIsPartial(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	env.backend.setErr("SaveDraft", mail.ErrPartial)

	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.ErrorIs(t, err, mail.ErrPartial)
	require.Empty(t, env.backend.discarded)
	env.requireReplaced(a, ref, true)
}

// The new version is saved, so the agent must not save it again. It gets the new
// ref, and it may still change or discard both versions.
func TestUpdateDraftGivesTheNewRefWhenTheOldDraftStays(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	cause := errors.New("no")
	env.backend.setErr("DiscardDraft", cause)

	_, err := env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.ErrorIs(t, err, mail.ErrPartial)
	require.ErrorIs(t, err, cause)
	var replace *DraftReplaceError
	require.ErrorAs(t, err, &replace)
	require.Equal(t, mail.Ref("draft-2"), replace.NewRef)
	require.NotContains(t, err.Error(), "draft-2", "the text can reach a log, so it has no ref")
	env.requireOrigin(a, ref, store.DraftOriginAgent)
	env.requireReplaced(a, ref, true)
	env.requireOrigin(a, "draft-2", store.DraftOriginAgent)
	requireEntry(t, env.lastEntry(), "update_draft", audit.OutcomeError, "partial")
}

// A failure of the database is not proof that the user wrote the draft. The agent
// must not tell the user so.
func TestUpdateDraftReportsAFailureOfTheRecord(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	ref := env.agentDraft(a, mail.Compose{Subject: "Plan", Body: "Old"})
	_, err := env.f.rawDB().Exec(`DROP TABLE drafts`)
	require.NoError(t, err)

	_, err = env.svc.UpdateDraft(env.ctx(), a.ID, ref, DraftUpdate{Message: mail.Compose{Subject: "Plan", Body: "New"}})

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUserDraft)
	require.Len(t, env.backend.saved, 1)
	require.Empty(t, env.backend.discarded)
}
