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
	netmail "net/mail"
	"strings"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/mail"
	"github.com/EmadMokhtar/email-mcp-go/internal/errtype"
	"github.com/EmadMokhtar/email-mcp-go/internal/policy"
	"github.com/EmadMokhtar/email-mcp-go/internal/store"
)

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
