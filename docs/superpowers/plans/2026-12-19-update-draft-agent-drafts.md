# `update_draft` for drafts of email-mcp — Implementation Plan (pull request 1 of 2)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An agent can replace a draft that email-mcp saved, with the new tool `update_draft`, so no second copy stays in the Drafts folder.

**Architecture:** A new store table records each draft that email-mcp saves. `update_draft` changes a draft only when its ref and its Message-ID match a row with origin `agent`. It saves the new version first, then moves the old one to the Trash. The tool returns a `dropped` list of what the new version no longer has.

**Tech Stack:** Go, SQLite (`modernc.org/sqlite`), `emersion/go-imap/v2`, `modelcontextprotocol/go-sdk`, `stretchr/testify`, Hugo for the docs site. No new dependency.

**Spec:** [docs/superpowers/specs/2026-11-30-update-draft-design.md](../specs/2026-11-30-update-draft-design.md), section "Delivery", item 1.

**Not in this plan:** everything in "Delivery", item 2 (the setting Confirm draft changes, the swap, `draft_discard`, `reply_to_emails`, the clean-up job). That plan is written after this pull request is merged, because it builds on the names that this one creates.

## Global Constraints

- `update_draft` needs Mail 3 (`policy.ActDraft`) and the token scope `email:draft`. It never sends anything.
- Only a message with the `\Draft` flag. Any other message is refused before anything changes.
- A draft of the user's is refused in this pull request, and nothing changes. `discard_draft` keeps its behavior.
- Save the new version first, then move the old one to the Trash. No code path may leave the user with no draft. Nothing is deleted for good.
- When the server is not sure who wrote a draft, the draft is the user's.
- No tool may let the agent write or change a row of the draft record.
- Logs and error texts never hold a ref, an address, a subject or a text from the mail server. One exception: the new ref in the text of a partial update, which email-mcp made itself.
- Comments, errors and docs use simple, direct English. A comment says why, like the comments around it.
- Commits are Conventional Commits and end with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Do not push and do not open a pull request. The user decides that.

## Review Focus

1. **A reply draft is updated with only a new body.** `create_draft` with `reply_to` fills in the recipients, so the agent may forget `to`. The new version then has no recipient. `dropped` must hold `to` (Task 5, `TestUpdateDraftSaysWhatWasDropped`).
2. **The account has no Trash folder that email-mcp can find.** Each update would leave a second copy. It must be refused before anything is saved (Task 5, `TestUpdateDraftRefusals`).
3. **The user edited the draft in a mail program, so the ref is gone.** The answer is "not found", and nothing is saved (Task 5, `TestUpdateDraftRefusals`).
4. **The same ref names another message**, for example after the account was connected to another server. The Message-ID differs, so the draft is the user's and is refused (Task 5, `TestUpdateDraftRefusals`).
5. **The kept attachments and the new ones are over 10 MB together.** The update is refused, and the old draft stays (Task 5, `TestUpdateDraftRefusals`).

## File Structure

| File | Responsibility |
|---|---|
| Create `internal/store/migrations/0014_drafts.sql` | The table `drafts` |
| Create `internal/store/drafts.go` | Put, get and delete one row of the draft record |
| Create `internal/service/drafts.go` | The draft use cases. `CreateDraft` and `DiscardDraft` move here from `write.go`, next to `UpdateDraft` |
| Modify `internal/domain/mail/mail.go`, `internal/provider/imapsmtp/fetch.go` | `Message.Bcc` and `Message.HasHTML` |
| Modify `internal/mime/build.go`, `internal/mime/body.go` | `BuildContext.Replaces`: the thread and the attachments of the old draft |
| Modify `internal/app/sender.go` | Forget the row after a send of a saved draft |
| Modify `internal/mcpserver/` (`write_tools.go`, `shape.go`, `errors.go`) | The tool, `bcc_emails`, the error texts |
| Modify `site/content/`, `README.md` | The docs |

---

### Task 1: The draft record in the store

**Files:**
- Create: `internal/store/migrations/0014_drafts.sql`, `internal/store/drafts.go`
- Test: `internal/store/drafts_test.go`

**Interfaces:**
- Produces:

```go
// DraftOrigin says who wrote the text of a draft.
type DraftOrigin string

const (
	DraftOriginAgent DraftOrigin = "agent"
	DraftOriginUser  DraftOrigin = "user"
)

// DraftRow is one draft that email-mcp saved.
type DraftRow struct {
	Tenant    account.TenantID
	Account   account.AccountID
	Ref       string
	MessageID string // with angle brackets
	Origin    DraftOrigin
	CreatedAt time.Time
}

func (s *Store) PutDraft(ctx context.Context, row *DraftRow) error // replaces a row with the same ref
func (s *Store) GetDraft(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) (*DraftRow, error) // ErrNotFound
func (s *Store) DeleteDraft(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) error // no row is no error
```

- [ ] **Step 1: Write the failing tests** in `internal/store/drafts_test.go`, in the style of `recipients_test.go`:

```go
func testDraft(tenant account.TenantID, acct account.AccountID, ref string) *DraftRow {
	return &DraftRow{Tenant: tenant, Account: acct, Ref: ref, MessageID: "<m1@example.com>",
		Origin: DraftOriginAgent, CreatedAt: testNow}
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
```

  Also write these tests:
  - `TestDraftRecordIsPerAccountAndTenant`: put `r1` for `a1` of the local tenant. `GetDraft` gives `ErrNotFound` for `a2` of the same tenant and for `a1` of `t2`. `DeleteDraft` for those two leaves the row of `a1`.
  - `TestDeletingAnAccountDeletesItsDrafts`: put a row, `DeleteAccount`, then `SELECT count(*) FROM drafts` is 0.
  - `TestDraftRecordRefusesBadInput`: `PutDraft` returns an error for an empty `Ref`, an empty `MessageID`, the origin `"other"`, and an account that does not exist.

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/store -run 'Draft' -count=1`
Expected: FAIL, `undefined: DraftRow`

- [ ] **Step 3: Write the migration.** Put a comment at the top, as in `0006_known_recipients.sql`. It says what the table is for, that a missing row means "the user's draft", and that `pending_id` and `replaces` are used by a later change (the swap).

```sql
CREATE TABLE drafts (
    tenant_id  TEXT    NOT NULL,
    account_id TEXT    NOT NULL,
    ref        TEXT    NOT NULL CHECK (ref <> ''),
    message_id TEXT    NOT NULL CHECK (message_id <> ''),
    origin     TEXT    NOT NULL CHECK (origin IN ('agent', 'user')),
    pending_id TEXT    NOT NULL DEFAULT '',
    replaces   TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, account_id, ref),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts (tenant_id, id) ON DELETE CASCADE,
    CHECK ((pending_id = '') = (replaces = ''))
);

CREATE INDEX drafts_by_replaces ON drafts (tenant_id, account_id, replaces);
```

- [ ] **Step 4: Implement the three methods** in `internal/store/drafts.go`. Check the ids with `validateAccountIDs`. Every query has the `tenant_id = ?` condition. `PutDraft` is an upsert on the primary key.

- [ ] **Step 5: Run the tests of the package**

Run: `go test -race ./internal/store -count=1`
Expected: PASS, also the existing tests of the migrations

- [ ] **Step 6: Commit**

```bash
git add internal/store
git commit -m "feat(store): record the drafts that email-mcp saves"
```

---

### Task 2: Read the Bcc and the HTML state of a draft

**Files:**
- Modify: `internal/domain/mail/mail.go` (type `Message`), `internal/provider/imapsmtp/fetch.go` (`newMessage`), `internal/mcpserver/shape.go` (`MessageOut`, `InvalidAddress`, `messageOut`)
- Test: `internal/provider/imapsmtp/fetch_test.go`, `internal/mcpserver/read_tools_test.go`

**Interfaces:**
- Produces, in `mail.Message`:

```go
	// Bcc is filled only for a draft (Summary.Draft). Any other message has none
	// here, also when the server reports one.
	Bcc []Address
	// HasHTML is true when the message has an HTML version of its body. It does
	// not depend on BodyOptions.
	HasHTML bool
```

- Produces, in `get_message`: `bcc_emails` (a list, never null).

- [ ] **Step 1: Write the failing provider test** in `fetch_test.go`:

```go
// The Bcc of a draft is the user's own text, and update_draft needs it. The Bcc
// of any other message stays hidden.
func TestGetMessageReadsTheBccOfADraftOnly(t *testing.T) {
	srv := imaptest.New(t)
	b := newTestBackend(t, srv)
	srv.Create("Drafts", imap.MailboxAttrDrafts)
	raw := "From: me@example.com\r\nTo: bob@example.com\r\nBcc: Carol <carol@example.com>\r\n" +
		"Subject: Plan\r\nMessage-ID: <d1@example.com>\r\nContent-Type: text/plain\r\n\r\nText\r\n"
	srv.Append("Drafts", []byte(raw), imap.FlagDraft)
	srv.Append("Drafts", []byte(raw))
	p := mustSearch(t, b, mail.Query{Folder: mail.AliasDrafts}, "")
	require.Len(t, p.Items, 2)

	for _, item := range p.Items {
		msg := mustGet(t, b, item.Ref, mail.BodyOptions{Format: mail.BodyNone})
		if msg.Draft {
			require.Equal(t, []mail.Address{{Name: "Carol", Email: "carol@example.com"}}, msg.Bcc)
		} else {
			require.Empty(t, msg.Bcc)
		}
		require.False(t, msg.HasHTML)
	}
}
```

  Add `TestGetMessageReportsAnHTMLVersion`: with `BodyNone`, `HasHTML` is true for a `multipart/alternative` message with a plain and an HTML part (`multiMail`), and false for `plainMail`. Match the argument types of `srv.Append` to its other callers in the file.

- [ ] **Step 2: Extend `TestGetMessagePassesTheBodyOptionsAndCleansEverything`** in `read_tools_test.go`. The stub message gets `Bcc: []mail.Address{{Email: "bcc" + rlo + "@x.example"}, {Email: "ok@x.example"}}`. Assert `out["bcc_emails"]` equals `[]any{"ok@x.example"}`. In `invalid_addresses`, the entry `{"field": "bcc", "address": "bcc\U0000fffd@x.example"}` stands between `cc` and `reply_to`.

- [ ] **Step 3: Run both tests to see them fail**

Run: `go test ./internal/provider/imapsmtp ./internal/mcpserver -run 'TestGetMessage' -count=1`
Expected: FAIL, `msg.Bcc undefined`

- [ ] **Step 4: Implement.** `newMessage` fills `Bcc` from `env.Bcc` only when `s.Draft` is true. `HasHTML` is true when a part of `st.shown` or `st.others` has `html`. `MessageOut` gets, after `CcEmails`:

```go
	BccEmails []string `json:"bcc_emails" jsonschema:"The Bcc addresses of a draft. Always empty for a message that is not a draft."`
```

  The schema text of `InvalidAddress.Field` becomes `The header of the address: from, to, cc, bcc or reply_to.`

- [ ] **Step 5: Run the tests of both packages**

Run: `go test -race ./internal/provider/imapsmtp ./internal/mcpserver ./internal/domain/... -count=1`
Expected: PASS

- [ ] **Step 6: Commit**

```bash
git add internal
git commit -m "feat(mcpserver): return the bcc of a draft in get_message"
```

---

### Task 3: Build a message that replaces a draft

**Files:**
- Modify: `internal/mime/build.go` (`BuildContext`, `Build`, `resolveThreading`), `internal/mime/body.go` (`OutgoingAttachments`)
- Test: `internal/mime/build_test.go`

**Interfaces:**
- Produces, in `mime.BuildContext`:

```go
	// Replaces is the old version of the draft that this message replaces, or
	// nil. The new version keeps its In-Reply-To and References headers as they
	// are, and it gets the OriginalAttachments. Build does not use it for a reply
	// or a forward.
	Replaces *mail.Message
```

- [ ] **Step 1: Write the failing tests** in `build_test.go`:

```go
func TestBuildKeepsTheThreadOfTheReplacedDraft(t *testing.T) {
	old := &mail.Message{MessageID: "<old@example.com>", InReplyTo: "<m2@example.com>",
		References: []string{"<m1@example.com>", "<m2@example.com>"}}
	msg, err := Build(
		mail.Compose{To: []string{"bob@example.com"}, Subject: "Re: Plan", Body: "New text"},
		BuildContext{From: mail.Address{Email: "me@example.com"}, ForDraft: true, Replaces: old})
	require.NoError(t, err)
	data := string(msg.Data)
	require.Contains(t, data, "In-Reply-To: <m2@example.com>\r\n")
	require.Contains(t, data, "References: <m1@example.com> <m2@example.com>\r\n")
	require.NotContains(t, data, "old@example.com", "the old version is not a part of the thread")
}

func TestBuildKeepsTheAttachmentsOfTheReplacedDraft(t *testing.T) {
	kept := mail.Attachment{AttachmentInfo: mail.AttachmentInfo{Filename: "plan.pdf", ContentType: "application/pdf"}, Data: []byte("old")}
	c := mail.Compose{Body: "x", Attachments: []mail.OutgoingAttachment{{Filename: "new.txt", ContentType: "text/plain", Data: []byte("new")}}}
	names := func(bc BuildContext) []string {
		var out []string
		for _, a := range OutgoingAttachments(c, bc) {
			out = append(out, a.Filename)
		}
		return out
	}
	require.Equal(t, []string{"plan.pdf", "new.txt"}, names(BuildContext{Replaces: &mail.Message{}, OriginalAttachments: []mail.Attachment{kept}}))
	require.Equal(t, []string{"new.txt"}, names(BuildContext{OriginalAttachments: []mail.Attachment{kept}}))
}
```

  Add a case to the first test: an `InReplyTo` and a `References` entry with a line break (`"<a@b>\r\nBcc: x@evil.example"`) are left out, and the message has no `evil.example`.

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/mime -run 'ReplacedDraft' -count=1`
Expected: FAIL, `unknown field Replaces`

- [ ] **Step 3: Implement.** `resolveThreading` takes the `BuildContext` in place of `original`. With `Replaces` and no reply, it uses `usableID` for each ID and adds nothing. `OutgoingAttachments` takes the original attachments for a forward that asks for them, or when `Replaces` is set and the message is no reply and no forward. Update the comments of `OriginalAttachments` and of `Build`.

- [ ] **Step 4: Run the tests of the package**

Run: `go test ./internal/mime -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/mime
git commit -m "feat(mime): keep the thread and the attachments of a replaced draft"
```

---

### Task 4: Record and forget drafts

**Files:**
- Create: `internal/service/drafts.go` (move `CreateDraft` and `DiscardDraft` here from `write.go`)
- Modify: `internal/service/write.go`, `internal/app/sender.go` (`accountReader`, `newSender`)
- Test: `internal/service/drafts_test.go` (move `TestDraftsNeedLevel3` and `TestCreateAndDiscardDraft` here), `internal/app/app_test.go`

**Interfaces:**
- Consumes: `store.PutDraft`, `store.DeleteDraft`, `store.DraftRow` (Task 1)
- Produces, in `package service`:

```go
// recordDraft remembers a draft that email-mcp saved. A failure is logged with
// the code "draft_record_failed" and changes nothing else: the draft then counts
// as the user's.
func (s *Service) recordDraft(ctx context.Context, acc access, ref mail.Ref, msg *mail.RawMessage, origin store.DraftOrigin)

// forgetDraft deletes the record of a draft that is gone. A failure is logged
// with the code "draft_forget_failed". A row left behind is harmless.
func (s *Service) forgetDraft(ctx context.Context, acc access, ref mail.Ref)

// rawMessageID returns the Message-ID of a built message, with angle brackets.
func rawMessageID(raw []byte) string
```

- Produces, in `accountReader` of `internal/app/sender.go`: `DeleteDraft(ctx context.Context, tenant account.TenantID, acct account.AccountID, ref string) error`

- [ ] **Step 1: Write the failing tests** in `internal/service/drafts_test.go`:

```go
func TestCreateDraftRecordsTheDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))

	ref, err := env.svc.CreateDraft(env.ctx(), a.ID, mail.Compose{Subject: "Plan", Body: "Text"})
	require.NoError(t, err)

	row, err := env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
	require.NoError(t, err)
	require.Equal(t, store.DraftOriginAgent, row.Origin)
	require.Regexp(t, `^<[0-9a-f]{32}@example\.com>$`, row.MessageID)
	require.Contains(t, string(env.backend.saved[0].Data), "Message-ID: "+row.MessageID)

	require.NoError(t, env.svc.DiscardDraft(env.ctx(), a.ID, ref))
	_, err = env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(ref))
	require.ErrorIs(t, err, store.ErrNotFound)
}
```

  Also write these tests:
  - `TestDiscardDraftKeepsTheRecordWhenItFails`: with `env.backend.setErr("DiscardDraft", mail.ErrUnsupported)`, the row is still there after the call.
  - `TestCreateDraftWorksWithoutTheRecord`: drop the table with `env.f.rawDB().Exec("DROP TABLE drafts")`. `CreateDraft` still returns `draft-1` and no error. The log has `draft_record_failed` and does not have `draft-1`.

  In `app_test.go`, extend `TestSenderDiscardsTheDraftAfterTheSend`: put a row for `draft-ref-1` first, and assert `store.ErrNotFound` after the send. Extend `TestSenderDiscardErrorDoesNotChangeTheResult`: the row of `draft-ref-secret` is still there.

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/service ./internal/app -run 'Draft' -count=1`
Expected: FAIL, the new assertions give `not found`

- [ ] **Step 3: Implement.** Both helpers run with `context.WithoutCancel` and `endTimeout`, because the mail server has already done the change. `CreateDraft` records after `SaveDraft` returned a ref. `DiscardDraft` forgets only when the backend returned no error. `newSender` forgets after a discard that worked, and logs a failure with the code `draft_forget_failed`. No log line holds a ref.

- [ ] **Step 4: Run the tests of both packages**

Run: `go test -race ./internal/service ./internal/app -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/service internal/app
git commit -m "feat(service): remember which drafts email-mcp saved"
```

---

### Task 5: The use case `UpdateDraft`

**Files:**
- Modify: `internal/service/drafts.go`, `internal/service/write.go` (`toolUpdateDraft = "update_draft"`, `auditCode`), `internal/service/accounts.go` (`auditTools`)
- Test: `internal/service/drafts_test.go`, `internal/service/write_test.go` (`writeUses`), `internal/service/settings_test.go` (`TestAuditToolsListsEveryRecordedTool`)

**Interfaces:**
- Consumes: `store.GetDraft` (Task 1), `mail.Message.Bcc` and `.HasHTML` (Task 2), `mime.BuildContext.Replaces` (Task 3), `recordDraft`, `forgetDraft`, `rawMessageID` (Task 4), and the existing `originalAttachments`, `checkShownAddresses`, `aliasFolder`
- Produces:

```go
// DraftUpdate is the new version of a draft.
type DraftUpdate struct {
	// Message is the whole new version. ReplyTo and ForwardOf must be nil: the
	// new version keeps the thread of the old one.
	Message mail.Compose
	// KeepAttachments copies every attachment of the old version.
	KeepAttachments bool
}

// DraftUpdateResult is the result of UpdateDraft.
type DraftUpdateResult struct {
	Status  string   // DraftDone
	Ref     mail.Ref // the new version
	Dropped []string // the codes below, in this order. Never nil.
}

const DraftDone = "done"

// The codes of DraftUpdateResult.Dropped.
const (
	DroppedTo          = "to"
	DroppedCc          = "cc"
	DroppedBcc         = "bcc"
	DroppedSubject     = "subject"
	DroppedAttachments = "attachments"
	DroppedFormatting  = "formatting"
)

var (
	ErrUserDraft     // wraps ErrInvalidRequest: the draft is the user's
	ErrNoTrashFolder // wraps ErrInvalidRequest: no Trash folder for the old version
)

// DraftReplaceError means that the new version was saved, and the old version
// was not moved to the Trash, or the server did not say so. It matches
// mail.ErrPartial and Err.
type DraftReplaceError struct {
	NewRef mail.Ref
	Err    error
}

func (s *Service) UpdateDraft(ctx context.Context, id account.AccountID, ref mail.Ref, u DraftUpdate) (*DraftUpdateResult, error)
```

- [ ] **Step 1: Write the test helper and the main test:**

```go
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
	}
	for _, v := range c.To {
		m.To = append(m.To, mail.Address{Email: v})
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

func TestUpdateDraftReplacesTheDraft(t *testing.T) {
	env := newWriteEnv(t)
	a := env.account(level(account.MailDraft))
	old := env.agentDraft(a, mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Hi [NAME]"},
		func(m *mail.Message) { m.InReplyTo, m.References = "<m1@example.com>", []string{"<m1@example.com>"} })

	res, err := env.svc.UpdateDraft(env.ctx(), a.ID, old, DraftUpdate{
		Message: mail.Compose{To: []string{"bob@example.com"}, Subject: "Plan", Body: "Hi Bob"}})

	require.NoError(t, err)
	require.Equal(t, &DraftUpdateResult{Status: "done", Ref: "draft-2", Dropped: []string{}}, res)
	require.Contains(t, string(env.backend.saved[1].Data), "Hi Bob")
	require.Contains(t, string(env.backend.saved[1].Data), "In-Reply-To: <m1@example.com>")
	require.Equal(t, []mail.Ref{old}, env.backend.discarded)
	requireEntry(t, env.lastEntry(), "update_draft", audit.OutcomeOK, "no_confirmation")

	_, err = env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, string(old))
	require.ErrorIs(t, err, store.ErrNotFound)
	row, err := env.f.store.GetDraft(env.ctx(), env.f.tenant, a.ID, "draft-2")
	require.NoError(t, err)
	require.Equal(t, store.DraftOriginAgent, row.Origin, "the new version can be updated again")
}
```

- [ ] **Step 2: Write `TestUpdateDraftRefusals`,** a table test. Each case starts with one `agentDraft`, changes one thing, calls `UpdateDraft`, and asserts the error with `require.ErrorIs`. After each case, `env.backend.saved` still has 1 message and `env.backend.discarded` is empty.

| Case | What changes | Error |
|---|---|---|
| not a draft | `m.Draft = false` | `ErrNotADraft` |
| no record | `store.DeleteDraft` first | `ErrUserDraft` |
| origin is the user | `store.PutDraft` with `DraftOriginUser` | `ErrUserDraft` |
| another message under the ref | `m.MessageID = "<other@example.com>"` | `ErrUserDraft` |
| the draft is gone | delete it from `env.backend.originals` | `mail.ErrNotFound`, and the row is deleted |
| no Trash folder | remove the folder with `mail.AliasTrash` from `env.backend.folders` | `ErrNoTrashFolder` |
| too many attachments | the old draft lists attachment `2` of 6 MiB in `m.Attachments` and `env.backend.attachments`; `KeepAttachments: true` and one new file of 5 MiB | `mail.ErrTooLarge` |
| both bodies | `Body` and `HTMLBody` | `ErrBodyAndHTML` |
| a reply | `Message.ReplyTo` is set | `ErrInvalidRequest` |

- [ ] **Step 3: Write `TestUpdateDraftSaysWhatWasDropped`,** a table test on `res.Dropped`:

| Old draft | New version | `Dropped` |
|---|---|---|
| to bob, subject, body | only `Body` | `["to", "subject"]` |
| to bob, bcc carol | to bob | `["bcc"]` |
| to bob, bcc carol | to bob and `Carol <CAROL@example.com>` | `[]` (she still gets it) |
| HTML body | plain `Body`, same recipients and subject | `["formatting"]` |
| HTML body | `HTMLBody`, same recipients and subject | `[]` |
| one attachment | same text, `KeepAttachments: false` | `["attachments"]` |
| one attachment | same text, `KeepAttachments: true` | `[]`, and the saved message has the file name |

- [ ] **Step 4: Write the failure tests:**
  - `TestUpdateDraftKeepsTheOldDraftWhenTheSaveFails`: `setErr("SaveDraft", errors.New("no"))` after `agentDraft`. `discarded` is empty, and the row of the old draft is still there.
  - `TestUpdateDraftGivesTheNewRefWhenTheOldDraftStays`: `setErr("DiscardDraft", errors.New("no"))`. The error matches `mail.ErrPartial`. With `errors.As`, `DraftReplaceError.NewRef` is `draft-2`. Both rows have the origin `agent`. The entry is `audit.OutcomeError` with the detail `partial`.
  - In `TestDraftsNeedLevel3`: `UpdateDraft` gives a `*PermissionError`, and `env.backend.getCalls` is 0.
  - Add `UpdateDraft` to `writeUses` and `"update_draft"` to the list of `TestAuditToolsListsEveryRecordedTool`.

- [ ] **Step 5: Run the tests to see them fail**

Run: `go test ./internal/service -run 'UpdateDraft|DraftsNeedLevel3|AuditTools' -count=1`
Expected: FAIL, `env.svc.UpdateDraft undefined`

- [ ] **Step 6: Implement `UpdateDraft`** in this order. The order is the safety of the feature:
  1. `begin` with `policy.ActDraft` and `toolUpdateDraft`.
  2. Refuse a `Message` with `ReplyTo` or `ForwardOf`, or with both bodies.
  3. `GetMessage(ref, BodyNone)`. On `mail.ErrNotFound` or `mail.ErrRefStale`, `forgetDraft(ref)` and return the error.
  4. Refuse when `Draft` is false.
  5. Refuse unless the row of `ref` has origin `agent` and its `MessageID` equals the one of the message and is not empty. An error of the store that is not `store.ErrNotFound` is returned as it is.
  6. `ListFolders`, and refuse when `aliasFolder(folders, mail.AliasTrash)` is empty.
  7. Read the kept attachments with `originalAttachments`. Build with `mime.Build` (`ForDraft: true`, `Replaces: old`, and `From`, `Self`, `Now` as in `buildMessage`), then `checkShownAddresses`.
  8. `SaveDraft`, then `recordDraft` with `store.DraftOriginAgent`.
  9. `DiscardDraft(ref)`. On an error, return a `*DraftReplaceError`. Otherwise `forgetDraft(ref)`.
  10. `finish` with `detailNoConfirmation`.

  An old address counts as dropped when `msg.Recipients` does not have it (`strings.EqualFold`). `auditCode` gives `refused("user_draft")` and `refused("no_trash_folder")`, before the case of `ErrInvalidRequest`.

- [ ] **Step 7: Run the tests of the package**

Run: `go test -race ./internal/service -count=1`
Expected: PASS

- [ ] **Step 8: Commit**

```bash
git add internal/service
git commit -m "feat(service): replace a draft that email-mcp saved"
```

---

### Task 6: The tool `update_draft`

**Files:**
- Modify: `internal/mcpserver/write_tools.go`, `internal/mcpserver/errors.go`
- Test: `internal/mcpserver/write_tools_test.go`, `internal/mcpserver/capture_test.go` (`keptArguments`), `internal/e2e/security_test.go`, `internal/e2e/capture_test.go`

**Interfaces:**
- Consumes: `Service.UpdateDraft`, `DraftUpdate`, `DraftReplaceError`, `ErrUserDraft`, `ErrNoTrashFolder` (Task 5)
- Produces:

```go
// MessageIn holds the fields of a message that create_draft, send_message and
// update_draft share: To, Cc, Bcc, Subject, Body, HTMLBody, Attachments. They
// move here from ComposeIn with their tags. ComposeIn embeds it.
type MessageIn struct{ /* the seven fields */ }

type updateDraftInput struct {
	Account string `json:"account" jsonschema:"Account id from list_accounts."`
	Ref     string `json:"ref" jsonschema:"Ref of the draft to replace. Pass it back unchanged."`
	MessageIn
	KeepAttachments bool `json:"keep_attachments,omitempty" jsonschema:"true to keep every attachment of the old version. Files in attachments are added to them."`
}

type UpdateDraftOut struct {
	Status  string   `json:"status" jsonschema:"done"`
	Ref     string   `json:"ref" jsonschema:"Ref of the new version. The old ref no longer works."`
	Dropped []string `json:"dropped" jsonschema:"What the old version had and the new version does not: to, cc, bcc, subject, attachments, formatting. If you did not mean to remove it, call update_draft again with the new ref and all fields."`
}
```

- [ ] **Step 1: Write the failing tool test** in `write_tools_test.go`:

```go
func TestUpdateDraftTool(t *testing.T) {
	imapSrv := imaptest.New(t)
	imapSrv.Create("Drafts", imap.MailboxAttrDrafts)
	imapSrv.Create("Trash", imap.MailboxAttrTrash)
	e := newEnv(t, envOptions{})
	a := e.mailAccount(imapSrv, smtptest.New(t), func(a *account.Account) { a.Levels[account.AreaMail] = account.MailDraft })
	id := string(a.ID)
	res := callIn(t, e, "create_draft", map[string]any{"account": id, "to": []any{"you@example.com"},
		"bcc": []any{"carol@example.com"}, "subject": "Plan", "body": "Hi [NAME]"})
	require.False(t, res.IsError, textOf(t, res))
	old := structured(t, res)["ref"]
	res = callIn(t, e, "get_message", map[string]any{"account": id, "ref": old})
	require.Equal(t, []any{"carol@example.com"}, structured(t, res)["bcc_emails"])

	res = callIn(t, e, "update_draft", map[string]any{"account": id, "ref": old,
		"to": []any{"you@example.com"}, "subject": "Plan", "body": "Hi Bob"})

	require.False(t, res.IsError, textOf(t, res))
	out := structured(t, res)
	require.Equal(t, "done", out["status"])
	require.Equal(t, []any{"bcc"}, out["dropped"])
	require.NotEqual(t, old, out["ref"])
	require.Equal(t, []any{out["ref"]}, searchRefs(t, e, a, "@drafts"), "one draft, and the search gives the same ref")
	require.Len(t, searchRefs(t, e, a, "@trash"), 1)

	t.Run("a draft of the user is refused", func(t *testing.T) {
		imapSrv.Append("Drafts", []byte("From: me@example.com\r\nSubject: Mine\r\nMessage-ID: <u1@example.com>\r\n\r\nMy text\r\n"), imap.FlagDraft)
		before := searchRefs(t, e, a, "@drafts")
		require.Len(t, before, 2)
		for _, ref := range before {
			if ref == out["ref"] {
				continue
			}
			res := callIn(t, e, "update_draft", map[string]any{"account": id, "ref": ref, "body": "Changed"})
			require.True(t, res.IsError)
			require.Contains(t, textOf(t, res), "The user wrote this draft")
			require.True(t, strings.HasSuffix(textOf(t, res), endNoRepeat))
		}
		require.ElementsMatch(t, before, searchRefs(t, e, a, "@drafts"))
	})
}
```

- [ ] **Step 2: Extend the tests that list every tool:**
  - `wantTools` gets `"update_draft": {}`. The comment says twenty-one tools, and `require.Len` says 21.
  - Change the `ComposeIn{…}` literals of the file to the embedded `MessageIn`.
  - `TestComposeToolsPointToTheHTMLBody` also checks `update_draft`.
  - New `TestDraftToolsPointToUpdateDraft`: the description of `create_draft` contains `To change a saved draft, use update_draft, not a new create_draft.` The description of `update_draft` contains `read it with get_message first`, `bcc_emails` and `body_format html`.
  - The error table gets rows for `service.ErrUserDraft` (code `user_draft`), `service.ErrNoTrashFolder` (code `no_trash_folder`), `service.ErrNotADraft` with the tool `update_draft` (the text has `not changed` and not `sent`), and `&service.DraftReplaceError{NewRef: "new-ref", Err: errors.New("secret")}` (code `partial`, the text has `new-ref` and not `secret`).
  - `TestSendRefusesBodyAndHTMLBody` also runs for `update_draft`, with `"ref": "r1"` added for that tool only (the check comes before the read, so any ref works). The row "attachments too large for a draft" of the error table gets a copy for `update_draft`.
  - `keptArguments` gets `keep_attachments`.
  - In `internal/e2e/security_test.go`, `requiredLevel` gets `account.MailDraft`, and `args` gets `{"account": acct, "ref": draftRef, "body": markedBody(draftBody)}`. In `internal/e2e/capture_test.go`, call `update_draft` between `create_draft` and `discard_draft`, and discard the new ref.

- [ ] **Step 3: Run the tests to see them fail**

Run: `go test ./internal/mcpserver ./internal/e2e -count=1`
Expected: FAIL, `update_draft` is not a known tool

- [ ] **Step 4: Implement the tool.** Register it after `create_draft`, with `writeHints(false, false, false)`. `buildsMessage` includes it. The exact description of `update_draft`:

> Replace a saved draft with a new version, and move the old version to Trash. Returns the new ref. Use it to change a draft, for example to fill in placeholders. It replaces the whole draft: read it with get_message first, and pass back everything that must stay (bcc_emails as bcc). For a formatted draft, read it with body_format html and give html_body. A reply stays in its thread. Only a draft that email-mcp saved: a draft that the user wrote, or changed in a mail program, is refused. Needs Mail 3 (draft).

  Add to the description of `create_draft`, before "Returns the ref": `To change a saved draft, use update_draft, not a new create_draft.`

  The texts of `errors.go`. The case of `DraftReplaceError` comes before `mail.ErrPartial`, and the other new cases before `ErrInvalidRequest`:

| Error | Text (then `noRepeat`) |
|---|---|
| `ErrUserDraft` | The user wrote this draft, or changed it in a mail program, so update_draft does not change it. Nothing was changed. Tell the user what you would change. |
| `ErrNoTrashFolder` | This account has no Trash folder that email-mcp can find, so the old version of the draft has no place to go. Nothing was changed. Tell the user. |
| `ErrNotADraft`, for `update_draft` | The message is not a draft, so it was not changed. Search the folder @drafts for the draft. |
| `DraftReplaceError` | The new version was saved with the ref *NewRef*, but the old version may still be in the Drafts folder. Use the new ref. Search the folder @drafts, and discard the old version with discard_draft if it is there. |

- [ ] **Step 5: Run the tests**

Run: `go test -race ./internal/mcpserver ./internal/e2e -count=1`
Expected: PASS

- [ ] **Step 6: Commit**

```bash
git add internal
git commit -m "feat(mcpserver): add update_draft to change a saved draft" -m "Agents had no way to change a draft, so they saved a new copy each time.

Refs #106"
```

---

### Task 7: The docs, and the full check

**Files:**
- Modify, under `site/content/manual/`: `_index.md`, `daily-use/what-the-agent-can-do.md`, `daily-use/permission-levels.md`, `daily-use/confirmations.md`, `daily-use/full-autonomy-and-limits.md`, `getting-started/first-use.md`, `reference/known-limitations.md`, `reference/glossary.md`
- Modify, under `site/content/tech/`: `inside-the-server/permissions.md`, `inside-the-server/storage-and-secrets.md`, `security/security-design.md`
- Read, and change only if a sentence is now false: `README.md:20-23`, `site/content/_index.md:119-125`

- [ ] **Step 1: Correct each sentence that says `discard_draft` is the only way, or one of two ways, to move a draft to the Trash.** `update_draft` is now another one: it moves the old version there, at level 3, without a question, and it does not count toward the daily limit. Find them with `grep -rn "discard_draft" site/content`.

- [ ] **Step 2: Describe the tool** in `what-the-agent-can-do.md`. Add it to the row of level 3 and to "Details":
  - It replaces the whole draft. The old version goes to the Trash, so the user can get it back.
  - It changes only drafts that email-mcp saved and that nobody changed since. For any other draft, the agent must ask the user to make the change.
  - `dropped` says what the new version no longer has.
  - `get_message` shows the Bcc of a draft, and of no other message.

- [ ] **Step 3: Add the limits** to `known-limitations.md`: a draft that the user wrote or edited cannot be changed yet; a draft from before this version counts as the user's; a mail server that changes the Message-ID of a saved draft makes it count as the user's; if the move to the Trash fails, both versions stay; `update_draft` needs the same server features and the same Trash folder as `discard_draft`.

- [ ] **Step 4: Update the tech docs.** `permissions.md`: the row of level 3, and the rule "who wrote the draft" with the reason why a header or a tag is no proof. `storage-and-secrets.md`: a row `Draft record | drafts` in "The tables". The row "Plain: everything else" covers the refs and Message-IDs, so name them there. `security-design.md`: `UpdateDraft` next to `DiscardDraft`, with `TestUpdateDraftRefusals` as its test. Add `internal/service/drafts.go` and `internal/store/drafts.go` to the `code_areas` of the pages that cover them.

- [ ] **Step 5: Run every check**

Run: `make test`
Expected: exit status 0

Run: `make lint`
Expected: no findings

Run: `make site`
Expected: exit status 0 (it needs Chrome). It checks links, `code_areas` and tables.

Run: `{ git diff --name-only --no-renames origin/main; git ls-files --others --exclude-standard; } | go run ./test/docscheck`
Expected: no output, exit status 0

- [ ] **Step 6: Commit**

```bash
git add site README.md
git commit -m "docs: explain update_draft in the manual and the tech docs"
```
