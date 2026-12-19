package service

// This file holds the use cases of drafts, and the record of the drafts that
// email-mcp saved.
//
// The record says who wrote a draft. The agent may change a draft that it wrote,
// and not one that the user wrote. Only the functions of this file write the
// record, and no tool lets the agent do it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
	"slices"
	"strings"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/mail"
	"github.com/EmadMokhtar/email-mcp-go/internal/errtype"
	"github.com/EmadMokhtar/email-mcp-go/internal/mime"
	"github.com/EmadMokhtar/email-mcp-go/internal/policy"
	"github.com/EmadMokhtar/email-mcp-go/internal/store"
)

// DraftUpdate is the new version of a draft.
type DraftUpdate struct {
	// Message is the whole new version. ReplyTo and ForwardOf must be nil: the
	// new version keeps the thread of the old one.
	Message mail.Compose
	// KeepAttachments copies every attachment of the old version. The
	// attachments of Message are added to them.
	KeepAttachments bool
}

// DraftDone is the status of an update that was carried out.
const DraftDone = "done"

// DraftUpdateResult is the result of UpdateDraft.
type DraftUpdateResult struct {
	// Status is DraftDone.
	Status string
	// Ref is the ref of the new version. The old ref no longer works.
	Ref mail.Ref
	// Dropped says what the old version had and the new version does not. It
	// holds the codes below, in their order, and no text of the message. It is
	// never nil.
	Dropped []string
}

// The codes of DraftUpdateResult.Dropped. An address that moved to another field
// is not dropped.
const (
	DroppedTo          = "to"
	DroppedCc          = "cc"
	DroppedBcc         = "bcc"
	DroppedSubject     = "subject"
	DroppedAttachments = "attachments"
	DroppedFormatting  = "formatting"
)

var (
	// ErrUserDraft means that the user wrote the draft, or changed it in a mail
	// program, so the agent may not change it. It is also the answer when the
	// service is not sure. It matches ErrInvalidRequest.
	ErrUserDraft = fmt.Errorf("%w: the draft is not one that email-mcp saved, so it is not changed", ErrInvalidRequest)

	// ErrNoTrashFolder means that the account has no Trash folder, so the old
	// version of a draft has no place to go. It matches ErrInvalidRequest.
	ErrNoTrashFolder = fmt.Errorf("%w: the account has no Trash folder for the old version of the draft", ErrInvalidRequest)

	// ErrNoBody means that a new version of a draft has no text. The update
	// replaces the whole draft, so the text of the old version would be gone. It
	// matches ErrInvalidRequest.
	ErrNoBody = fmt.Errorf("%w: the new version of the draft has no body", ErrInvalidRequest)

	// ErrDraftQueued means that the draft waits in the outbox, or is being sent.
	// The outbox has its own copy of the old text, and that copy would still go
	// out. It matches ErrInvalidRequest.
	ErrDraftQueued = fmt.Errorf("%w: the draft waits in the outbox to be sent", ErrInvalidRequest)
)

// DraftReplaceError means that the new version of a draft was saved, and that the
// old version was not moved to Trash, or that the mail server did not say so. It
// matches mail.ErrPartial and Err. Its text does not hold the ref.
type DraftReplaceError struct {
	// NewRef is the ref of the new version.
	NewRef mail.Ref
	// Err is why the old version was not moved.
	Err error
}

func (e *DraftReplaceError) Error() string {
	return "service: the new version of the draft was saved, but the old version may still be there: " + e.Err.Error()
}

// Unwrap returns mail.ErrPartial and the cause.
func (e *DraftReplaceError) Unwrap() []error { return []error{mail.ErrPartial, e.Err} }

// CreateDraft saves a new draft and returns its ref. It needs Mail 3. A reply or
// a forward reads the original message first. The draft keeps its Bcc header.
// mime.Build makes it, so a draft follows the same rules as a send: its HTML is
// cleaned, and text with hidden characters is refused.
//
// The draft is recorded as the agent's, so the agent can change it later.
func (s *Service) CreateDraft(ctx context.Context, id account.AccountID, c mail.Compose) (mail.Ref, error) {
	acc, b, err := s.begin(ctx, id, policy.ActDraft, toolCreateDraft)
	if err != nil {
		return "", err
	}
	msg, _, err := s.buildMessage(ctx, b, acc.Account, c, true)
	if err == nil {
		// A draft can be sent from another mail program, where nothing checks
		// it, so it cannot hold an address that a send would refuse.
		err = checkShownAddresses(msg)
	}
	if err != nil {
		s.finish(ctx, acc, toolCreateDraft, 1, nil, "", err)
		return "", err
	}
	ref, err := b.SaveDraft(ctx, msg)
	if err == nil {
		s.recordDraft(ctx, acc, ref, msg, store.DraftOriginAgent)
	}
	s.finish(ctx, acc, toolCreateDraft, 1, nil, "", err)
	return ref, agentError(err)
}

// DiscardDraft moves a draft to Trash. It needs Mail 3. The backend refuses a
// message that is not a draft, and it never deletes mail for good.
func (s *Service) DiscardDraft(ctx context.Context, id account.AccountID, ref mail.Ref) error {
	acc, b, err := s.begin(ctx, id, policy.ActDraft, toolDiscardDraft)
	if err != nil {
		return err
	}
	err = b.DiscardDraft(ctx, ref)
	if err == nil {
		s.forgetDraft(ctx, acc, ref)
	}
	s.finish(ctx, acc, toolDiscardDraft, 1, nil, "", err)
	return agentError(err)
}

// UpdateDraft replaces a draft that the agent wrote with a new version. It needs
// Mail 3. It never sends anything, and it never deletes mail for good: the old
// version goes to Trash.
//
// A mail server cannot change a message that it has. So the new version is a new
// message, with a new ref. It keeps the thread of the old one (In-Reply-To and
// References). Everything else comes from u, and the result says what the new
// version no longer has.
//
// The order is what keeps the draft of the user safe:
//  1. The permission, before the mailbox is read.
//  2. The checks: the new version has a body, the message is a draft, the agent
//     wrote it (see checkAgentDraft), it does not wait in the outbox, and the
//     account has a Trash folder. Without one, each update would leave a second
//     copy.
//  3. The new version is built and saved.
//  4. Only then the old version goes to Trash. So a failure at any point leaves
//     at least one version. When this last step fails, the error is a
//     *DraftReplaceError with the new ref.
func (s *Service) UpdateDraft(ctx context.Context, id account.AccountID, ref mail.Ref, u DraftUpdate) (*DraftUpdateResult, error) {
	acc, b, err := s.begin(ctx, id, policy.ActDraft, toolUpdateDraft)
	if err != nil {
		return nil, err
	}
	res, err := s.replaceDraft(ctx, acc, b, ref, u)
	s.finish(ctx, acc, toolUpdateDraft, 1, nil, detailNoConfirmation, err)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// replaceDraft does the steps 2 to 4 of UpdateDraft.
func (s *Service) replaceDraft(ctx context.Context, acc access, b mail.Backend, ref mail.Ref, u DraftUpdate) (*DraftUpdateResult, error) {
	switch {
	case u.Message.ReplyTo != nil || u.Message.ForwardOf != nil:
		return nil, fmt.Errorf("%w: a new version of a draft keeps the thread of the old one", ErrInvalidRequest)
	case u.Message.Body != "" && u.Message.HTMLBody != "":
		return nil, ErrBodyAndHTML
	case strings.TrimSpace(u.Message.Body) == "" && strings.TrimSpace(u.Message.HTMLBody) == "":
		return nil, ErrNoBody
	}

	old, err := b.GetMessage(ctx, ref, mail.BodyOptions{Format: mail.BodyNone})
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrRefStale) {
			s.forgetDraft(ctx, acc, ref)
		}
		return nil, err
	}
	if !old.Draft {
		return nil, ErrNotADraft
	}
	if err := s.checkAgentDraft(ctx, acc, ref, old); err != nil {
		return nil, err
	}
	queued, err := s.d.Store.DraftWaitsInOutbox(ctx, acc.Principal.Tenant, acc.Account.ID, string(ref))
	if err != nil {
		return nil, err
	}
	if queued {
		return nil, ErrDraftQueued
	}
	folders, err := b.ListFolders(ctx)
	if err != nil {
		return nil, err
	}
	if aliasFolder(folders, mail.AliasTrash) == "" {
		return nil, ErrNoTrashFolder
	}

	msg, err := s.buildNewVersion(ctx, b, acc.Account, ref, old, u)
	if err != nil {
		return nil, err
	}
	newRef, err := b.SaveDraft(ctx, msg)
	if err != nil {
		return nil, agentError(err)
	}
	s.recordDraft(ctx, acc, newRef, msg, store.DraftOriginAgent)
	if err := b.DiscardDraft(ctx, ref); err != nil {
		return nil, &DraftReplaceError{NewRef: newRef, Err: err}
	}
	s.forgetDraft(ctx, acc, ref)
	return &DraftUpdateResult{Status: DraftDone, Ref: newRef, Dropped: droppedParts(old, msg, u)}, nil
}

// checkAgentDraft returns ErrUserDraft unless the agent wrote the draft: its ref
// has a record with the origin "agent", and the message has the Message-ID of the
// record. An IMAP message never changes under its ref. The Message-ID covers the
// case that the ref names a message of another server, after the account was
// connected again.
//
// When the record cannot be read, the error is that failure. It does not say who
// wrote the draft.
func (s *Service) checkAgentDraft(ctx context.Context, acc access, ref mail.Ref, m *mail.Message) error {
	row, err := s.d.Store.GetDraft(ctx, acc.Principal.Tenant, acc.Account.ID, string(ref))
	if errors.Is(err, store.ErrNotFound) {
		return ErrUserDraft
	}
	if err != nil {
		return err
	}
	if row.Origin != store.DraftOriginAgent || m.MessageID == "" || m.MessageID != row.MessageID {
		return ErrUserDraft
	}
	return nil
}

// buildNewVersion builds the new version of the draft old. It follows the same
// rules as CreateDraft.
func (s *Service) buildNewVersion(ctx context.Context, b mail.Backend, a *account.Account, ref mail.Ref, old *mail.Message, u DraftUpdate) (*mail.RawMessage, error) {
	bc := mime.BuildContext{
		From:     mail.Address{Name: a.DisplayName, Email: a.Address},
		Self:     []string{selfAddress(a)},
		Now:      s.d.Now(),
		ForDraft: true,
		Replaces: old,
	}
	if u.KeepAttachments {
		var err error
		if bc.OriginalAttachments, err = originalAttachments(ctx, b, ref, old.Attachments); err != nil {
			return nil, err
		}
	}
	msg, err := mime.Build(u.Message, bc)
	if err != nil {
		return nil, err
	}
	if err := checkShownAddresses(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// droppedParts returns the codes of what old has and the new version msg, built
// from u, does not.
func droppedParts(old *mail.Message, msg *mail.RawMessage, u DraftUpdate) []string {
	lost := func(list []mail.Address) bool {
		return slices.ContainsFunc(list, func(a mail.Address) bool {
			return !slices.ContainsFunc(msg.Recipients, func(r string) bool { return strings.EqualFold(r, a.Email) })
		})
	}
	lostFile := func(i mail.AttachmentInfo) bool {
		return !slices.ContainsFunc(u.Message.Attachments, func(o mail.OutgoingAttachment) bool { return o.Filename == i.Filename })
	}
	dropped := []string{}
	for _, part := range []struct {
		code string
		lost bool
	}{
		{DroppedTo, lost(old.To)},
		{DroppedCc, lost(old.Cc)},
		{DroppedBcc, lost(old.Bcc)},
		{DroppedSubject, old.Subject != "" && u.Message.Subject == ""},
		{DroppedAttachments, !u.KeepAttachments && slices.ContainsFunc(old.Attachments, lostFile)},
		{DroppedFormatting, old.HasHTML && u.Message.HTMLBody == ""},
	} {
		if part.lost {
			dropped = append(dropped, part.code)
		}
	}
	return dropped
}

// ---------------------------------------------------------------- the record

// recordDraft remembers a draft that email-mcp saved. It runs also when ctx has
// ended, because the mail server has the draft already.
//
// A failure is logged with a fixed code and changes nothing else: an error would
// make the agent save the draft again. The draft then has no record, so it
// counts as the user's, which is the safe side.
func (s *Service) recordDraft(ctx context.Context, acc access, ref mail.Ref, msg *mail.RawMessage, origin store.DraftOrigin) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	err := s.d.Store.PutDraft(wctx, &store.DraftRow{
		Tenant:    acc.Principal.Tenant,
		Account:   acc.Account.ID,
		Ref:       string(ref),
		MessageID: rawMessageID(msg.Data),
		Origin:    origin,
		CreatedAt: s.d.Now(),
	})
	if err != nil {
		s.d.Logger.Error("service: a draft was saved but not recorded, so it counts as a draft of the user",
			"code", "draft_record_failed", "error_types", errtype.Chain(err))
	}
}

// forgetDraft deletes the record of a draft that is gone. It runs also when ctx
// has ended. A failure is logged with a fixed code. A record that is left behind
// does no harm: its ref never names another message of the folder.
func (s *Service) forgetDraft(ctx context.Context, acc access, ref mail.Ref) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	if err := s.d.Store.DeleteDraft(wctx, acc.Principal.Tenant, acc.Account.ID, string(ref)); err != nil {
		s.d.Logger.Warn("service: the record of a draft that is gone was not deleted",
			"code", "draft_forget_failed", "error_types", errtype.Chain(err))
	}
}

// rawMessageID returns the Message-ID of a message that mime.Build made, with
// its angle brackets, or an empty string when there is none.
func rawMessageID(raw []byte) string {
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(msg.Header.Get("Message-ID"))
}
