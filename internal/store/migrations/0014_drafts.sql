-- 0014_drafts: the drafts that email-mcp saved.
--
-- An agent may change a draft that email-mcp saved. It must not change a draft
-- that the user wrote. This table says which is which. A draft with no row here
-- is the user's. So a missing row is always the safe side.
--
-- ref is the reference of the draft: its folder, UIDVALIDITY and UID. An IMAP
-- message never changes under its UID, so the same ref means the same content.
-- When the user edits the draft in a mail program, the program saves a new
-- message with a new UID, and that one has no row. message_id is the Message-ID
-- of the draft, with angle brackets. It is a second check: the same ref can name
-- another message after the account was connected to another server.
--
-- Nothing in the message itself can take the place of this table. Anyone can
-- write a header, and the agent can add a tag.
--
-- origin is "agent" or "user". The store package owns the names. "user" is for a
-- draft that email-mcp saved with text that the user wrote.
--
-- replaced is 1 from the moment at which an update starts to save a new version of
-- the draft. The outbox then takes no message that was made from this one, so its
-- old text cannot go out after the update. The row stays when the draft is gone: a
-- send that read the draft before the update can still reach the outbox later.
--
-- pending_id and replaces are for a change of a user's draft that waits for the
-- user: the pending action, and the ref of the old version. They are both empty
-- or both set. No code sets them yet.
--
-- created_at is INTEGER Unix milliseconds in UTC. Deleting an account deletes its
-- rows. A row whose draft is gone does no harm: a ref never names a second
-- message of the same folder.
CREATE TABLE drafts (
    tenant_id  TEXT    NOT NULL,
    account_id TEXT    NOT NULL,
    ref        TEXT    NOT NULL CHECK (ref <> ''),
    message_id TEXT    NOT NULL CHECK (message_id <> ''),
    origin     TEXT    NOT NULL CHECK (origin IN ('agent', 'user')),
    pending_id TEXT    NOT NULL DEFAULT '',
    replaces   TEXT    NOT NULL DEFAULT '',
    replaced   INTEGER NOT NULL DEFAULT 0 CHECK (replaced IN (0, 1)),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, account_id, ref),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts (tenant_id, id) ON DELETE CASCADE,
    CHECK ((pending_id = '') = (replaces = ''))
);

-- Finds the change that waits for an old version.
CREATE INDEX drafts_by_replaces ON drafts (tenant_id, account_id, replaces);
