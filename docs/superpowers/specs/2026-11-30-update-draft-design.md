# Edit a saved draft (`update_draft`) — design

Issue: [#106](https://github.com/EmadMokhtar/email-mcp-go/issues/106).

## Intent

An agent saves a draft with `create_draft`. The user then asks for a change,
for example "fill in the placeholders" or "fix this sentence". Today the agent
cannot change the saved draft, so it saves a second one. After a few rounds,
the Drafts folder has many near-copies, and the user cleans them up by hand.

The user also writes drafts in a mail client, with placeholders such as
`[NAME]`, and asks the agent to fill them in. The agent must be able to change
those drafts too, but only with the user's approval, because the text is the
user's own.

## Goals

- A new tool, `update_draft`, replaces a draft with a new version and returns
  the new ref. No second copy stays in the Drafts folder.
- A draft that email-mcp created can be updated and discarded at Mail 3 with no
  question.
- A draft that the user wrote can be updated and discarded only after the user
  approves, when the new account setting **Confirm draft changes** is on.
- The tool descriptions make the agent update a draft instead of saving a new
  one.

## Non-goals

- Gmail and Microsoft Graph. Only IMAP exists today. The draft record (below)
  leaves room for a version marker, but nothing is built for those providers.
- Editing a part of a draft (a patch). `update_draft` replaces the whole draft.
- Deleting mail for good. The old version always goes to the Trash.
- Rate limits for drafts. Drafts are not counted today, and stay so.

## Anti-goals

These would make the feature a failure even if it works:

- The agent changes text that the user wrote without the user's approval
  (with the setting on), for example after a prompt injection in an incoming
  message.
- The agent can make a draft look like one that email-mcp created, and so skip
  the approval.
- Near-copies still pile up in the Drafts folder, for example after a rejected
  or expired approval.
- A failure leaves the user with no draft at all.

## Decisions made with the user

1. **Who wrote the draft decides.** A draft that email-mcp created: no
   confirmation. A draft that the user wrote: a confirmation when Confirm draft
   changes is on. The rule covers `update_draft` and `discard_draft`.
2. **Ask every time.** A draft that the user wrote stays "the user's" after an
   approved change. Every later change asks again.
3. **Full autonomy includes the new setting.** Full autonomy now means that
   Confirm sends, Confirm deletes and Confirm draft changes are all off.
4. **Approach B: save the new version now, confirm only the swap** (see
   Approaches).
5. **Show the agent every field, and let it pass them back.** `get_message`
   returns the Bcc of a draft. `update_draft` does not copy Bcc or Reply-To
   from the old draft on its own. The user knows the cost: a field that the
   agent leaves out is not in the new version.

## Approaches

**A. Store the change and do nothing until the user says yes.** The pending
action holds the whole new draft, encrypted, in the same form as a waiting send
(`composePayload`). On approval, the server builds and saves the new version,
then moves the old one to the Trash. Matches how sends work, and a rejection or
a time out leaves nothing behind. Costs more code: a draft-change view on the
approvals page, and a rebuild of the message at approval time.

**B. Save the new version now, and confirm only the swap (chosen).**
`update_draft` saves the new version as a second draft at once. Saving a draft
is already allowed at Mail 3 with no question, so this gives the agent no new
power. The pending action holds only the two refs. Approve: the old version
goes to the Trash. Reject or time out: the new version goes to the Trash. Less
code and small pending actions, and the preview reads both versions from the
mail server. Costs: two near-copies are in Drafts while the approval waits, and
a clean-up job must remove the new version when the approval expires.

**Dropped: mark email-mcp drafts with an IMAP keyword.** email-mcp shows IMAP
keywords as tags, and the agent can add tags with `tag_messages`. So the agent
could forge the mark. A header in the message (for example `X-Email-MCP`) is
dropped for the same reason: anyone can write a header.

The user chose B.

## Design

### 1. The draft record

A new store table records each draft that email-mcp saves. One migration
creates it.

| Column | Meaning |
|---|---|
| `tenant_id`, `account_id` | The account. Deleting the account deletes its rows (foreign key with `ON DELETE CASCADE`). |
| `ref` | The ref of the draft: folder, UIDVALIDITY and UID. |
| `message_id` | The Message-ID of the draft, with angle brackets. |
| `origin` | `agent` or `user`. |
| `pending_id` | The pending action of a swap that waits, or empty. Set only on the new version of a swap (see 5). |
| `replaces` | The ref of the old version of a swap that waits, or empty. Set and cleared together with `pending_id`. |
| `created_at` | Unix milliseconds. |

The primary key is `(tenant_id, account_id, ref)`. An index on
`(tenant_id, account_id, replaces)` finds the waiting swap of an old version.
The ref is not secret in the way a message body is, so it is stored as plain
text, like the refs in the outbox.

The swap needs `replaces` because the pending action cannot give the refs
back. The second call of an in-band answer must rebuild the payload to claim
the action (`confirm.Manager.Claim` hashes the payload that the caller gives),
and the agent sends only the old ref. A pending action that has ended also
loses its payload. So the record, not the pending action, links the two
versions. PR 1 creates the table with both columns.

Only the service writes rows, and only from `create_draft`, `update_draft` and
the swap. No tool lets the agent write or change a row.

### 2. The origin of a draft

- A draft is **the agent's** only when its ref has a row with origin `agent`,
  and the Message-ID of the message at that ref equals `message_id`. An IMAP
  message never changes under the same UID, so the same ref means the same
  content. The Message-ID check is a cheap second guard.
- Every other draft is **the user's**. This includes:
  - a draft written in a mail client;
  - an email-mcp draft that the user edited in a mail client (the client saves
    a new message with a new UID, so its ref has no row);
  - an email-mcp draft saved before this change;
  - a draft whose row has origin `user`.
- This fails closed: when the server is not sure, the draft is the user's.
- The origin carries over:
  - `create_draft` writes origin `agent`.
  - `update_draft` of an `agent` draft writes the new version as `agent`.
  - The new version of a swap (a draft of the user's) is written as `user`.
- A row is deleted when its draft is discarded, or sent with `send_message`
  (`draft_ref`). A row whose ref gives "not found" or "stale" when used is
  deleted too. A row left behind is harmless: a ref is never used again for
  another message.
- The row of a draft that `update_draft` replaces stays, with the mark
  `replaced`. The outbox takes no message that was made from a draft with this
  mark. *(Added after the review of pull request 1: a send that runs at the same
  time could put the old text in the outbox.)*

### 3. The setting Confirm draft changes

- `account.Account` gets `ConfirmDraftChanges bool`, next to `ConfirmSends` and
  `ConfirmDeletes`. The accounts table gets the column `confirm_draft_changes`
  with the same `CHECK (… IN (0, 1))` rule.
- It is **on** for a new account (`NewIMAPAccount`). The migration turns it on
  for every existing account, also for an account in full autonomy today. That
  account leaves full autonomy until the user turns the new switch off and
  ticks the risk box. *(My call: the safe default, and the user asked for the
  setting to be on.)*
- The settings page shows a third box: "Confirm draft changes: ask me before
  the agent changes or discards a draft that I wrote".
- **Full autonomy** now means that all three switches are off.
  `NeedsRiskAcceptance` changes its `autonomy` test to
  `!ConfirmSends && !ConfirmDeletes && !ConfirmDraftChanges`. Turning off only
  Confirm draft changes needs no risk box. The text `autonomyWarning` and the
  page error ("keep both confirmations off") name the three switches.

### 4. Policy

- A new action `ActChangeUserDraft`: level Mail 3 (Draft), verb "Changing a
  draft that the user wrote". `Decide` sets `NeedsConfirmation` to
  `ConfirmDraftChanges` for it.
- `ActDraft` stays as it is, with no confirmation. It covers `create_draft`,
  and `update_draft` and `discard_draft` of an `agent` draft.
- The token scope `email:draft` allows both actions, because both need level 3.
- The service first checks `ActDraft` (so a refusal for the level does not
  read the mailbox). It then reads the origin of the draft. For a draft of the
  user's, it calls `Decide` again with `ActChangeUserDraft`.

### 5. `update_draft`

**Input:** `account`, `ref` (the draft to replace), and the message fields of
`create_draft` except `reply_to` and `forward_of`: `to`, `cc`, `bcc`,
`subject`, `body` or `html_body`, `attachments`, and two new fields:
`keep_attachments` (bool) and `reply_to_emails` (a list).

- **The agent passes every field back.** The new version has only what the
  request has, apart from the thread headers. To make this possible,
  `get_message` returns every address of a draft, and not only the first 50 of a
  header. It also gets a new field `bcc_emails`. It is filled only for a message
  with the `\Draft` flag, from the Bcc of the IMAP envelope. `mail.Message`
  gets a `Bcc` field for it. `get_message` already returns `reply_to_emails`.
- **Reply-To is keep or drop.** `reply_to_emails` accepts only addresses that
  the Reply-To of the old draft has. Any other address is refused before
  anything changes. *(My call: `create_draft` cannot set a Reply-To today. A
  free field would let a prompt injection send the answers of a message to
  another person.)* An IMAP server fills an empty Reply-To of the envelope with
  the From address, so a Reply-To that equals the From address counts as none.
- **Nothing is lost without a word.** The service compares the old draft with
  the new version and lists what the new version does not have: recipients (To,
  Cc or Bcc), the subject, the end of the text, Reply-To, attachments, and the
  HTML formatting. The end of the text is in the list because an agent can read
  only the first page of a long draft and pass that back. The
  list is in the output (`dropped`) and in the preview. It holds fixed codes and
  no text of the message. *(My call: the agent can then correct itself, and the
  user sees the loss before the approval. To and Cc are in the list because
  `create_draft` with `reply_to` fills in the recipients itself, so an agent can
  forget to pass them back.)*
- **HTML formatting.** The outgoing cleaner of `mime.Build` removes styles and
  images. It keeps text, headings, lists, tables and links. So a formatted
  draft of the user's always loses its fonts, its colors and the images in its
  text, for example a logo in a signature. `dropped` says so each time the old
  draft has an HTML part, and known-limitations says so too.

- **Thread headers.** The server copies `In-Reply-To` and `References` from the
  old draft. The agent cannot give them. A reply that the user started in a
  mail client stays in its thread, although the agent has no ref of the
  original message.
- **Attachments.** `keep_attachments: true` copies every attachment of the old
  draft. `attachments` adds new ones. The 10 MB limit (`mime.MaxAttachmentBytes`)
  covers the kept and the new attachments together.
- The new version is built with `mime.Build`, like `create_draft`: the HTML
  cleaner, the check of shown addresses, a new Message-ID and Date. There is one
  exception: the new version may keep a recipient with characters outside ASCII
  before the `@`, when the old draft has it. A reply can put such an address in a
  draft.
- The server refuses a message without the `\Draft` flag before anything
  changes (the same check as `DiscardDraft`).
- A new version without a body is refused before anything changes. An agent that
  wants to change only a header could otherwise replace the text of the draft
  with nothing.
- A draft that waits in the outbox, or that is being sent, is refused. The outbox
  has its own copy of the old text. That copy would still go out, and the new
  version would stay in the Drafts folder as if it was never sent.
- An account without a Trash folder that email-mcp can find is refused before
  anything is saved. The old version would have no place to go, and each update
  would leave a second copy.

**Output:** `status` (`done`, `pending_approval` or `declined`), `ref` (the
new version), `dropped` (see above), and `approval_link` for
`pending_approval`.

**An `agent` draft** (no confirmation):

1. Mark the row of the old version as `replaced`. This fails when the draft waits
   in the outbox. The check and the mark are one SQL statement.
2. Save the new version (`SaveDraft`), and write its row as `agent`. If the save
   fails, take the mark away.
3. Move the old version to the Trash.
4. Return `done` and the new ref.

Steps 1 to 3 go on when the caller cancels the call, for at most 2 minutes. A
stop in the middle would leave two versions.

If step 3 fails, the error wraps `mail.ErrPartial` and gives the new ref, so
the agent does not save a third copy. The old version keeps its `agent` row, so
the agent can discard it later with no question.

**A draft of the user's, with the setting off:** the same steps, but the new
version is written as `user`.

**A draft of the user's, with the setting on (the swap):**

1. Save the new version, and write its row as `user`.
2. Create a pending action of the new kind `draft_update`. Its payload is
   `{"v":1,"old":<ref>,"new":<ref>}`. Its hash binds the approval to the two
   refs. Write the pending id and the old ref (`replaces`) into the row of the
   new version.
3. Ask the user: in band (an elicitation) when the client can, else
   `pending_approval` with a link to the approvals page. This reuses `ask`,
   `claimAnswer` and `declineAnswer`, as `Trash` does. The second call of an
   in-band answer gives only the old ref: the service finds the new ref by
   `replaces`, rebuilds the payload, and then claims or declines.
4. **Approve** (in band, or on the web page), in this order:
   1. Check that both versions are still there and still drafts. If the new
      version is gone, the action ends as `rejected`, and the old version
      does not change. If the old version is gone, clear `pending_id` and
      `replaces`, and end the action as `rejected`: the new version stays,
      because it is the only copy.
   2. Claim the action (state `approved`).
   3. Clear `pending_id` and `replaces` on the new version. This is the mark
      that the swap was approved, and it is written before anything moves.
   4. Move the old version to the Trash, and delete its row.
   5. End the action as `done`. Return `done` and the new ref.
5. **Reject or decline:** move the new version to the Trash, and delete its
   row. Return `declined`. The old version does not change.
6. **Expiry:** a clean-up job runs in the existing 5-minute sweep loop of
   `app` (next to `sweepBackends`). It looks at each row that has a
   `pending_id` whose action no longer waits (expired, rejected, or gone).
   The job uses the backend cache with the tenant and account of the row,
   like the outbox sender does.
   - If the old version (`replaces`) is still there as a draft: move the new
     version to the Trash, and delete its row.
   - Else: only clear `pending_id` and `replaces`. The new version is the
     only copy, so it stays.
   - If the new version is gone: delete its row.
   - A failed move is tried again on the next sweep.

**The safety rule:** the server moves the new version to the Trash only when
the swap is known not to be approved, and the old version is still there as a
draft. So the user always keeps at least one version. Some cases:

- A crash after step 4.2 and before 4.3: `ExpireStaleApproved` later expires
  the action. The row still has `pending_id`, and the old version is still
  there, so the clean-up moves the new version to the Trash. The user keeps
  the old version, and can ask for the change again.
- A crash after step 4.3 and before 4.4: the row has no `pending_id`, so the
  clean-up does nothing. The user has both versions, and loses nothing.

If step 2 or 3 fails after step 1, the server moves the new version to the
Trash. If that fails too, the error wraps `mail.ErrPartial` and gives the new
ref.

**Rules while a swap waits:**

- **The newest request wins.** A second `update_draft` on the same old ref
  finds the waiting swap by `replaces`. It rejects the waiting action, moves
  its new version to the Trash, and starts a new swap. *(My call: an agent that
  lost the in-band answer can try again at once, and no third copy stays.)*
- The new version of a waiting swap cannot be updated or discarded. The error
  says that it waits for the user's approval, and gives the ref of the old
  version (`replaces`) to change instead.
- The agent may send the new version with `send_message` before the approval.
  That needs Mail 4 and goes through Confirm sends as today. The send deletes
  the row of the new version, so a later approval finds the new version gone
  and changes nothing (step 4.1).

### 6. `discard_draft`

- An `agent` draft, or a draft of the user's with the setting off: as today.
  Move to the Trash, delete the row.
- A draft of the user's with the setting on: a pending action of the new kind
  `draft_discard`. Its payload is the ref, like a Trash action. The user
  approves in band or on the web page. Approve: move to the Trash. Reject: no
  change.
- The MCP handler gets the confirmation code of `trash_messages`
  (`confirmAnswer`, `modeFor`, `confirmationRequest`). The output gets `status`
  and `approval_link`, like `TrashResultOut`. `discarded` stays, true only for
  `done`.

**Behavior change:** today `discard_draft` moves any draft to the Trash with no
question. After this change, it asks for a draft of the user's when the setting
is on. The commit body and the user manual say so.

### 7. Previews

- `confirm.Manager.Create` accepts the two new kinds.
- **`draft_update`:** the account, the new subject and recipients, the start of
  the new body (500 characters, as for a send), and one line for each part
  that changed: subject, recipients (with Bcc), Reply-To, body, attachments.
  Then the `dropped` list of `update_draft`. The in-band message shows the
  same.
- **The approvals page** shows, for `draft_update`, the whole old text and the
  whole new text, read from the mail server by the two refs. Both are fixed
  under their refs, so the page shows what the user approves. Every text is
  cleaned with `mime.CleanUntrusted` and shown as text, never as HTML.
- **`draft_discard`:** one line, like a Trash line: date, recipients, subject.

### 8. Audit

- `update_draft` gets its own tool name in the audit log.
- Each call writes one entry with how it got the go-ahead:
  `no_confirmation`, `confirmed_in_band` or `approved_on_web`, as today.
- A wait writes `pending_approval`, with the reason `confirm_draft_changes`.
- The expiry clean-up writes an entry for each draft that it moves to the
  Trash.

### 9. Tool descriptions

- `create_draft`: "To change a saved draft, use `update_draft`, not a new
  `create_draft`."
- `update_draft`: replaces the whole draft, and keeps the thread headers. Read
  the draft with `get_message` first, and pass back every field that must stay,
  also `bcc_emails` and `reply_to_emails`. For a formatted draft, read it with
  `body_format` `html` and give `html_body`. A draft that the user edited in a
  mail client has a new ref: search the `@drafts` folder to find it. A draft
  that the user wrote may need the user's approval.
- `discard_draft`: may need the user's approval for a draft that the user
  wrote.
- Tests fail if these hints are removed (the pattern of issue #62).

### 10. Docs

- Tech docs: `site/content/tech/inside-the-server/permissions.md`, the security
  design page, `site/content/tech/mail/mail-backend.md`.
- User manual: `what-the-agent-can-do.md`, `permission-levels.md`,
  `confirmations.md`, `full-autonomy-and-limits.md`, `known-limitations.md`.

## Delivery

Two pull requests, each with its own issue (the project rule: one issue for
each pull request). *(My call: each one is small enough to review, and the
first is useful alone.)*

1. **The draft record and `update_draft` for drafts of the agent.** The table,
   the origin rule, `update_draft` for `agent` drafts, thread headers,
   `keep_attachments`, `dropped`, the Bcc of a draft in `get_message`, the tool
   descriptions, and the docs of these parts. In this pull request,
   `update_draft` refuses a draft of the user's with a clear error, and
   `discard_draft` does not change.
2. **Drafts of the user.** The setting, full autonomy, `ActChangeUserDraft`, the
   swap, `draft_discard`, the previews and the approvals page, the clean-up
   job, `reply_to_emails`, the `dropped` codes for Reply-To and for styles and
   images, and the docs of these parts. (A draft that email-mcp saved has no
   Reply-To, and its HTML is already cleaned, so the first pull request does not
   need these.)

## Left to the builder

- The names and the numbers of the migrations.
- Where the draft record lives in the code (a store file and a small service
  helper), and the names of its methods.
- How `buildMessage` takes the thread headers and the kept attachments of the
  old draft (a new field in `mail.Compose`, or a separate path).
- The exact wording of the previews, the errors and the tool descriptions,
  in the plain style of the project.
- The test files and the test names.

## Calls I made (for the user to check)

- The migration turns Confirm draft changes on for every existing account,
  also for accounts in full autonomy.
- `update_draft` does not take `reply_to` or `forward_of`. It always keeps the
  thread headers of the old draft.
- `keep_attachments` keeps all attachments or none.
- `get_message` shows Bcc only for a draft, not for other messages.
- `update_draft` can keep or drop the Reply-To of the old draft, but it cannot
  set a new one.
- `update_draft` returns a `dropped` list, and the preview shows it.
- The draft record links the two versions of a swap (`replaces`), and the
  safety rule in section 5 decides when the new version goes to the Trash.
- A second `update_draft` on the same draft replaces a waiting swap.
- The expiry clean-up runs every 5 minutes, in the existing sweep loop.
- Two pull requests, the first for drafts of the agent only.
