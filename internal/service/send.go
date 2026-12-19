package service

// This file holds sending: Send with its confirmation, the canonical payload of
// a send, the preview, the known recipients, CancelSend and SendStatus.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	netmail "net/mail"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EmadMokhtar/email-mcp-go/internal/audit"
	"github.com/EmadMokhtar/email-mcp-go/internal/confirm"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/mail"
	"github.com/EmadMokhtar/email-mcp-go/internal/mime"
	"github.com/EmadMokhtar/email-mcp-go/internal/outbox"
	"github.com/EmadMokhtar/email-mcp-go/internal/policy"
	"github.com/EmadMokhtar/email-mcp-go/internal/store"
)

// The statuses of a send. "queued", "sending", "sent", "failed" and "cancelled"
// are the states of the outbox item. The others are states of an action that
// waits for the user.
const (
	SendSent            = "sent"
	SendQueued          = "queued"
	SendSending         = "sending"
	SendFailed          = "failed"
	SendCancelled       = "cancelled"
	SendPendingApproval = "pending_approval"
	SendDeclined        = "declined"
	SendExpired         = "expired"
)

// cancelledResult is the result id of a send action that the agent withdrew
// with CancelSend before the user answered. SendStatus reports such an action as
// "cancelled". An action that the user rejected has no result id, and is
// "declined".
const cancelledResult = "cancelled"

// The limits of building a message.
const (
	// maxDraftBytes is the largest draft that Send reads: 25 MB.
	maxDraftBytes = 25 << 20
	// maxForwardChars is the most characters of the original text that a forward
	// carries. It is the largest page that the backend returns.
	maxForwardChars = 100000
	// previewChars is the most characters of the body in a preview.
	previewChars = 500
	// previewRecipientNameChars is the most characters of the display name of one
	// recipient in a preview.
	previewRecipientNameChars = 100
	// sendPayloadVersion is the version of the send payload format.
	sendPayloadVersion = 1
	// maxSendPayloadBytes is the largest send payload: 15 MB, the largest HTTP
	// request body. The payload waits in the database until the user answers.
	maxSendPayloadBytes = 15 << 20
	// knownRecipientsLabel makes the key of the known-recipient hashes from the
	// server key. A new label gives new keys, and the old hashes no longer match.
	knownRecipientsLabel = "known-recipients/v1"
)

// SendResult is the result of a send, or the status of one.
type SendResult struct {
	// Status is one of the Send* statuses.
	Status string
	// SendID names the send for CancelSend and SendStatus. It is the id of the
	// outbox item, or the id of the action while it waits for the user.
	SendID string
	// SendAt is the end of the undo window of a queued send. Until then the
	// send can be cancelled. It is nil for any other status.
	SendAt *time.Time
	// ApprovalLink is the page where the user approves a send that waits. It
	// never holds a token.
	ApprovalLink string
}

var (
	// ErrDraftNotFromAccount means that the draft is not from the address of the
	// account, so the service does not send it from that account.
	ErrDraftNotFromAccount = errors.New("service: the draft is not from the address of this account, so it is not sent")

	// ErrNotADraft means that the message to send as a draft, or to change with
	// UpdateDraft, does not have the draft state. Only a draft is sent as it was
	// saved, and only a draft is changed. It matches ErrInvalidRequest.
	ErrNotADraft = fmt.Errorf("%w: the message is not a draft, so it is not sent or changed. Use a saved draft, or write a new message", ErrInvalidRequest)

	// ErrBodyAndHTML means that a message has both a body and an HTML body. Most
	// mail programs show the HTML, while a preview could show the other text, so
	// such a message is refused. The text part is made from the HTML. It matches
	// ErrInvalidRequest.
	ErrBodyAndHTML = fmt.Errorf("%w: give body or html_body, not both; the text part is made from the HTML", ErrInvalidRequest)

	// ErrDraftUnreadable means that a draft cannot be read in full (a header over
	// a limit, too many parts, nesting that is too deep), or that its HTML cannot
	// be turned into text. Its attachments or its text could then be missing
	// from the preview, so it is not sent. It matches ErrInvalidRequest.
	ErrDraftUnreadable = fmt.Errorf("%w: the draft cannot be read in full, so the user cannot see all of it. Write a new message", ErrInvalidRequest)

	// ErrSendNotFound means that the account has no send with this id.
	ErrSendNotFound = errors.New("service: no send with this id for this account")

	// ErrHiddenAddress means that an envelope recipient (to, cc, bcc, or an
	// address that a reply adds) has a character that mime.CleanUntrusted
	// removes or changes: one that is hidden or changes how text is shown. A
	// confirmation shows cleaned text, so the user could not see the exact
	// address. Such a message is not sent. It matches ErrInvalidRequest.
	ErrHiddenAddress = fmt.Errorf("%w: an address has a character that is hidden or changes how text is shown, "+
		"so the user could not see the exact address. Use the plain address", ErrInvalidRequest)

	// ErrInexactDomain means that an envelope recipient has a domain outside
	// ASCII with no exact ASCII form: it has none, or IDNA would change the
	// domain first (mime.HasExactASCIIDomain). The ASCII form next to an address
	// is how the user tells it from a look-alike, and it must be the form of the
	// domain that the message goes to. Such a message is not sent. This also
	// stops a reply to all with one such address: leaving the address out would
	// change who the message goes to without a word. It matches
	// ErrInvalidRequest.
	ErrInexactDomain = fmt.Errorf("%w: an address has a domain with no exact ASCII form, "+
		"so the user could not check where the message goes", ErrInvalidRequest)
)

// sendDeps checks that every part that a send needs is set up (see confirmDeps).
func (s *Service) sendDeps() error {
	if err := s.confirmDeps(); err != nil {
		return err
	}
	if s.d.Outbox == nil || s.d.Vault == nil {
		return errors.New("service: the outbox and the vault must be set up to send")
	}
	return nil
}

// Send sends a new message (c) or a saved draft (draft). Exactly one of them
// must be set. It needs Mail 4.
//
// The order is:
//  1. The permission (Decide), before anything else.
//  2. The message is built: from c with mime.Build (a reply or a forward reads
//     the original first), or from the draft with GetRaw (at most 25 MB) and
//     mime.FromDraft. A draft must have the draft state, checked before it is
//     read, and must be from the address of the account. The payload of the
//     request is at most 15 MB.
//  3. The limits that can never allow it: more recipients than the account
//     allows in one message (counted on the final envelope, after a reply to all
//     adds people), or a send limit of 0.
//  4. The confirmation: when the account has ConfirmSends, when a recipient has
//     a character outside printable ASCII (it can look like another address),
//     or when the account has the new-recipient check and a recipient was
//     never sent to. A first call stores
//     the request and returns a NeedsConfirmation (in band) or
//     "pending_approval" with a link (fallback). A second call with an answer
//     acts only when the user accepted.
//  5. The limiter counts the send at the moment it goes to the outbox, so a send
//     that is declined or refused uses no quota.
//  6. The outbox gets the message with the undo window: UndoWindowConfirmed when
//     the user confirmed, UndoWindowAuto otherwise. A draft goes with its ref,
//     and the sender of the outbox moves it to Trash after the delivery.
//
// What the user confirms is the request: the payload of the action is a
// canonical JSON of c or of the draft ref (see newSendRequest). When the answer
// comes, the message is built again from the payload, and it is sent only if it
// still matches the preview that the user saw. Otherwise the error wraps
// confirm.ErrPayloadChanged.
//
// A message built from c holds only what a preview can show: mime.Build cleans
// its HTML and refuses text with hidden characters (mime.ErrHiddenText). A draft
// goes out as it was saved (see draftContent).
//
// While the program stops (see Stop), Send returns ErrStopping before step 1
// and changes nothing.
//
// Every call is in the audit log, with the envelope recipients.
func (s *Service) Send(ctx context.Context, id account.AccountID, c *mail.Compose, draft *mail.Ref, mode ConfirmMode, ans *ConfirmAnswer) (*SendResult, *NeedsConfirmation, error) {
	if err := s.sendDeps(); err != nil {
		return nil, nil, err
	}
	end, err := s.beginAction()
	if err != nil {
		s.recordRefusal(ctx, id, toolSend, err)
		return nil, nil, err
	}
	defer end()
	acc, b, err := s.begin(ctx, id, policy.ActSend, toolSend)
	if err != nil {
		return nil, nil, err
	}
	req, err := newSendRequest(c, draft)
	if err == nil {
		mode, err = confirmChannel(acc.Principal, mode, ans)
	}
	if err != nil {
		s.finish(ctx, acc, toolSend, 1, nil, "", err)
		return nil, nil, err
	}
	msg, preview, err := s.prepareSend(ctx, b, acc.Account, req)
	if err != nil {
		s.finish(ctx, acc, toolSend, 1, auditRecipients(msg), "", err)
		return nil, nil, err
	}
	if ans != nil {
		res, err := s.answerSend(ctx, acc, req, msg, preview, ans)
		return res, nil, err
	}

	lim := acc.Account.Limits
	reason := ""
	switch {
	case acc.Decision.NeedsConfirmation:
		reason = "confirm_sends"
	case mime.HasNonASCIIAddress(msg.Recipients):
		// Such an address can look like one that the user knows, so it counts
		// as new every time, with the new-recipient check on or off.
		reason = "new_recipient"
	case lim.NewRecipientCheck:
		unknown, err := s.hasNewRecipient(ctx, acc, msg.Recipients)
		if err != nil {
			s.finish(ctx, acc, toolSend, 1, auditRecipients(msg), "", err)
			return nil, nil, err
		}
		if unknown {
			reason = "new_recipient"
		}
	}
	if reason == "" {
		res, err := s.deliver(ctx, acc, msg, req.draft, lim.UndoWindowAuto, "", detailNoConfirmation)
		return res, nil, err
	}

	a, err := s.ask(ctx, acc, toolSend, confirm.KindSend, req.payload, preview, mode, auditRecipients(msg), reason)
	if err != nil {
		return nil, nil, err
	}
	if mode == ConfirmInBand {
		return nil, &NeedsConfirmation{Pending: a.pending, RequestState: a.state}, nil
	}
	return &SendResult{Status: SendPendingApproval, SendID: a.pending.ID, ApprovalLink: a.link}, nil, nil
}

// answerSend handles the second call of an in-band confirmation. A "no" ends the
// action and sends nothing. A "yes" claims the action, checks that the message is
// still the one in the preview, and sends it with the confirmed window.
func (s *Service) answerSend(ctx context.Context, acc access, req *sendRequest, msg *mail.RawMessage, preview confirm.Preview, ans *ConfirmAnswer) (*SendResult, error) {
	recipients := auditRecipients(msg)
	if !ans.Accepted {
		p, err := s.declineAnswer(ctx, acc, confirm.KindSend, req.payload, ans)
		if err != nil {
			s.finish(ctx, acc, toolSend, 1, recipients, "", err)
			return nil, err
		}
		s.recordOutcome(ctx, acc, toolSend, 1, recipients, audit.OutcomeDeclined, "declined")
		return &SendResult{Status: SendDeclined, SendID: p.ID}, nil
	}

	p, err := s.claimAnswer(ctx, acc, confirm.KindSend, req.payload, ans)
	if err != nil {
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return nil, err
	}
	if !samePreview(p.Preview, preview) {
		s.endAction(ctx, acc.Principal.Tenant, p.ID, confirm.StateRejected, "")
		err := errMessageChanged()
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return nil, err
	}
	return s.deliver(ctx, acc, msg, req.draft, acc.Account.Limits.UndoWindowConfirmed, p.ID, detailInBand)
}

// approveSend is ApprovePending for a send.
//
// It builds the message again with rebuildApproval, the function that makes the
// approval page. So Approve sends only a message that the page can show in
// full: when the page cannot build the whole message, Approve fails too (fail
// closed). pending.Preview must be the preview as it was stored.
func (s *Service) approveSend(ctx context.Context, pending *confirm.Pending, payload []byte) error {
	acc, b, err := s.begin(ctx, pending.Account, policy.ActSend, toolSend)
	if err != nil {
		return err
	}
	t := acc.Principal.Tenant
	req, built, _, err := s.rebuildApproval(ctx, b, acc.Account, pending.Preview, payload)
	recipients := built.auditRecipients()
	switch {
	case errors.Is(err, confirm.ErrPayloadChanged):
		// The same payload will not give the message that the user saw, so the
		// action can never be carried out.
		s.endWaiting(ctx, t, pending.ID)
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return err
	case err != nil:
		// The action keeps waiting: the problem may pass (a server that does not
		// answer), and the user can still reject it.
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return err
	}
	if err := checkSendLimits(acc.Account.Limits, built.msg); err != nil {
		// The action keeps waiting: the user may change a limit.
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return err
	}
	if err := s.d.Confirm.Transition(ctx, t, pending.ID, confirm.StatePending, confirm.StateApproved, ""); err != nil {
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return err
	}
	_, err = s.deliver(ctx, acc, built.msg, req.draft, acc.Account.Limits.UndoWindowConfirmed, pending.ID, detailOnWeb)
	return err
}

// rebuildApproval builds the message of a send action that waits for the web
// page again, from its stored request, and returns what the approval page shows
// of it. Approve and the page both use it, so the page shows in full exactly
// the message that Approve sends.
//
// It fails when the message cannot be built now (for example the mail server
// does not answer for a reply), when an envelope recipient cannot be shown
// exactly (ErrHiddenAddress), or when the message is not the one of the stored
// preview (an error that matches confirm.ErrPayloadChanged).
//
// stored must be the preview as it was stored, not cleaned for the page: the
// comparison is between the raw values on both sides. A cleaned copy would not
// match a recipient with a hidden character, and the page would fall back while
// Approve still sent the message.
//
// When the message was built, it is returned with an error too, for the audit
// entry. The request is returned when the payload could be read.
func (s *Service) rebuildApproval(ctx context.Context, b mail.Backend, a *account.Account, stored confirm.Preview, payload []byte) (*sendRequest, *builtSend, *SendDetail, error) {
	req, err := decodeSendPayload(payload)
	if err != nil {
		return nil, nil, nil, err
	}
	built, err := s.buildForConfirmation(ctx, b, a, req)
	if err != nil {
		return req, built, nil, err
	}
	if !samePreview(stored, built.preview) {
		return req, built, nil, errMessageChanged()
	}
	return req, built, detailOf(built), nil
}

// errMessageChanged is the error for a message that, built again, is not the one
// that the preview showed.
func errMessageChanged() error {
	return fmt.Errorf("%w: built again, the message is not the one that the user saw (recipients, sender, subject or text changed). Ask again", confirm.ErrPayloadChanged)
}

// deliver counts the send against the send limit and gives the message to the
// outbox. pendingID is the approved action that this carries out, or "" when
// there was no confirmation. how is the audit code of a success.
//
// When the limiter refuses, or the outbox cannot store the message, nothing is
// sent and the action is rejected. Once the outbox has the message, it owns it,
// and the action is done with the id of the outbox item. The recipients become
// known when the outbox accepted the message ("sent" or "queued").
func (s *Service) deliver(ctx context.Context, acc access, msg *mail.RawMessage, draft mail.Ref, window time.Duration, pendingID, how string) (*SendResult, error) {
	t, id := acc.Principal.Tenant, acc.Account.ID
	recipients := auditRecipients(msg)
	if err := s.d.Limiter.Reserve(ctx, t, id, policy.CountSend, 1, acc.Account.Limits); err != nil {
		s.endAction(ctx, t, pendingID, confirm.StateRejected, "")
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return nil, err
	}
	item, err := s.d.Outbox.Enqueue(ctx, t, id, msg, window, draft)
	if errors.Is(err, store.ErrDraftReplaced) {
		err = ErrDraftReplaced
	}
	if err != nil {
		s.endAction(ctx, t, pendingID, confirm.StateRejected, "")
		s.finish(ctx, acc, toolSend, 1, recipients, "", err)
		return nil, err
	}
	if item.Status == outbox.StatusSent || item.Status == outbox.StatusQueued {
		s.rememberRecipients(ctx, acc, msg.Recipients)
	}
	s.endAction(ctx, t, pendingID, confirm.StateDone, item.ID)
	if item.Status == outbox.StatusFailed {
		s.recordOutcome(ctx, acc, toolSend, 1, recipients, audit.OutcomeError, "send_failed")
	} else {
		s.recordOutcome(ctx, acc, toolSend, 1, recipients, audit.OutcomeOK, how)
	}
	return resultOf(item), nil
}

// resultOf returns the result for an outbox item.
func resultOf(item *outbox.Item) *SendResult {
	res := &SendResult{Status: string(item.Status), SendID: item.ID}
	if item.Status == outbox.StatusQueued {
		at := item.SendAfter
		res.SendAt = &at
	}
	return res
}

// auditRecipients returns the envelope recipients of msg for the audit log, or
// nil when there is no message or when it has more recipients than one entry
// can hold (such a message is refused).
func auditRecipients(msg *mail.RawMessage) []string {
	if msg == nil || len(msg.Recipients) > maxRecipients {
		return nil
	}
	return slices.Clone(msg.Recipients)
}

// ---------------------------------------------------------------- building

// prepareSend builds the message of a request, refuses an envelope recipient
// that a confirmation could not show exactly (ErrHiddenAddress), checks the
// limits that can never allow it, and makes its preview. When the message was
// built and is refused, the message is returned with the error, for the audit
// entry.
//
// It runs before the user is asked, and again when the answer comes in band,
// so no action ever waits for a message with such a recipient.
func (s *Service) prepareSend(ctx context.Context, b mail.Backend, a *account.Account, req *sendRequest) (*mail.RawMessage, confirm.Preview, error) {
	built, err := s.buildForConfirmation(ctx, b, a, req)
	if err == nil {
		err = checkSendLimits(a.Limits, built.msg)
	}
	if err != nil {
		return built.message(), confirm.Preview{}, err
	}
	return built.msg, built.preview, nil
}

// checkSendLimits refuses a message that the limits of the account can never
// allow: more recipients than one message may have, or a send limit of 0.
func checkSendLimits(lim account.Limits, msg *mail.RawMessage) error {
	if err := checkLimit(policy.CountRecipients, lim, len(msg.Recipients)); err != nil {
		return err
	}
	return checkLimit(policy.CountSend, lim, 1)
}

// builtSend is a send request built into its message, with what a confirmation
// shows of it.
type builtSend struct {
	msg     *mail.RawMessage
	content sendContent
	// preview is set only when the message may be shown to the user.
	preview confirm.Preview
}

// message returns the built message, or nil when nothing was built.
func (b *builtSend) message() *mail.RawMessage {
	if b == nil {
		return nil
	}
	return b.msg
}

// auditRecipients returns the recipients of the built message for the audit
// log, or nil when nothing was built.
func (b *builtSend) auditRecipients() []string {
	return auditRecipients(b.message())
}

// buildForConfirmation builds the message of a request and makes its preview.
// It refuses with ErrHiddenAddress a message with an envelope recipient that
// mime.CleanUntrusted would change: a confirmation shows cleaned text, so the
// user would not see the exact address. When the message was built and is
// refused, it is returned with the error, for the audit entry.
func (s *Service) buildForConfirmation(ctx context.Context, b mail.Backend, a *account.Account, req *sendRequest) (*builtSend, error) {
	msg, content, err := s.buildSend(ctx, b, a, req)
	if err != nil {
		return nil, err
	}
	built := &builtSend{msg: msg, content: content}
	if err := checkShownAddresses(msg); err != nil {
		return built, err
	}
	built.preview = previewOf(a, msg, content)
	return built, nil
}

// checkShownAddresses returns ErrHiddenAddress when an envelope recipient of the
// message has a character that a reader cannot see, so a confirmation could not
// show the exact address. It returns ErrInexactDomain when the recipient has no
// ASCII form of its domain to show next to it. The errors never hold the address.
// The sender is the address of the account, which the agent cannot choose.
func checkShownAddresses(msg *mail.RawMessage) error {
	for _, r := range msg.Recipients {
		if mime.MarkInvisible(r) != r {
			return ErrHiddenAddress
		}
		if !mime.HasExactASCIIDomain(r) {
			return ErrInexactDomain
		}
	}
	return nil
}

// sendContent is what the preview shows of the content of a message.
type sendContent struct {
	// body is the whole cleaned text that the recipient sees: the text of every
	// part that a mail client shows (see mime.LayoutOf), with the HTML turned
	// into text. It is cleaned as a whole, never cut first, so no hidden
	// characters before the text can push the text out of the preview.
	body string
	// hidden is how many characters of what is sent cleaning removed. A new
	// message has none, because it cannot hold them. A draft can.
	hidden int
	// padding is how many characters of white space a preview takes away from
	// body (see paddingRunes).
	padding int
	// hash covers what goes out, not only what the preview shows (see
	// confirm.Preview.BodyHash).
	hash string
	// attachments are the file names of the attachments, in the order of the
	// message, and types are their media types, by position.
	attachments, types []string
}

// buildSend builds the message to send: from the Compose of the request, or from
// the saved draft. It also returns what the preview shows of its content. A
// draft must have the draft state (ErrNotADraft), be from the address of the
// account (ErrDraftNotFromAccount), and be readable in full, its HTML included
// (ErrDraftUnreadable). A draft that UpdateDraft has replaced is refused
// (ErrDraftReplaced) before anyone is asked. The outbox checks this again, for an
// update that starts later (see store.MarkDraftReplaced).
func (s *Service) buildSend(ctx context.Context, b mail.Backend, a *account.Account, req *sendRequest) (*mail.RawMessage, sendContent, error) {
	if req.compose != nil {
		msg, atts, err := s.buildMessage(ctx, b, a, *req.compose, false)
		if err != nil {
			return nil, sendContent{}, err
		}
		return msg, composedContent(msg.Data, atts), nil
	}
	switch row, err := s.d.Store.GetDraft(ctx, a.TenantID, a.ID, string(req.draft)); {
	case err == nil && row.Replaced:
		return nil, sendContent{}, ErrDraftReplaced
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return nil, sendContent{}, err
	}
	// Only a real draft is sent as it is. A received message with a From forged
	// to the user's own address, or an old message in Sent, is not one. The
	// check comes before the message is read.
	head, err := b.GetMessage(ctx, req.draft, mail.BodyOptions{Format: mail.BodyNone})
	if err != nil {
		return nil, sendContent{}, err
	}
	if !head.Draft {
		return nil, sendContent{}, ErrNotADraft
	}
	raw, err := b.GetRaw(ctx, req.draft, maxDraftBytes)
	if err != nil {
		return nil, sendContent{}, err
	}
	msg, err := mime.FromDraft(raw)
	if err != nil {
		return nil, sendContent{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(msg.From), selfAddress(a)) {
		return nil, sendContent{}, ErrDraftNotFromAccount
	}
	content, err := draftContent(msg.Data)
	if err != nil {
		return nil, sendContent{}, err
	}
	return msg, content, nil
}

// composedContent reads a message that mime.Build made for the preview. Build
// makes the text part from the whole HTML when the request has HTML (a request
// with both a body and HTML is refused), so the text part is the text that the
// recipient sees, with the block of a forward.
//
// The text is read in full and cleaned before anything is cut, as for a draft.
// atts are the attachments that the message holds. The hash holds the text, the
// HTML and the attachments, and no header: mime.Build makes a new Message-ID, a
// new date and a new boundary each time, so the same request would give another
// hash of the whole message.
func composedContent(data []byte, atts []mail.OutgoingAttachment) sendContent {
	var names, types, sums []string
	for _, att := range atts {
		names = append(names, att.Filename)
		types = append(types, mime.AttachmentType(att))
		sums = append(sums, fmt.Sprintf("%s %x", att.ContentType, sha256.Sum256(att.Data)))
	}
	parsed, _ := mime.ParseMessage(bytes.NewReader(data), 0)
	if parsed == nil {
		return sendContent{hash: contentHash(string(data)), attachments: names, types: types}
	}
	clean, hidden := mime.CleanAndCount(parsed.Text)
	return sendContent{
		body:        clean,
		hidden:      hidden,
		padding:     paddingRunes(clean),
		hash:        contentHash(append([]string{parsed.Text, parsed.HTML}, sums...)...),
		attachments: names,
		types:       types,
	}
}

// paddingRunes returns how many characters of white space collapseSpace takes
// away from clean, a cleaned text. The preview adds them to the count of
// characters that it leaves out, so padding does not leave unseen.
//
// The line breaks at the two ends of the text do not count. Nearly every text
// ends with one, and the user would see a count for nothing. Their number holds
// almost no data.
func paddingRunes(clean string) int {
	return utf8.RuneCountInString(strings.Trim(clean, "\n")) - utf8.RuneCountInString(collapseSpace(clean))
}

// contentHash returns the SHA-256 of the parts in hex. The length of each part
// goes in first, so that text cannot move from one part to the next.
func contentHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// draftContent reads a whole draft for the preview: all the text that a mail
// client shows (see mime.LayoutOf), and the file names of its attachments.
//
// It gives ErrDraftUnreadable when the parser cannot read the draft in full (a
// part that it skipped could be an attachment that the user would not see; the
// parser reads 1 MB of each header, 10000 parts and a fixed depth, and a draft
// that create_draft saved stays far below these), and when the HTML cannot be
// turned into text (mime.ErrHTMLTooComplex). In that case the text part is not
// shown instead, because it can say something else than the HTML.
//
// A draft goes out as it was saved, so what a person wrote in another mail
// program keeps its styles and images. An agent cannot put such parts in a
// draft: create_draft goes through mime.Build. The hash covers every byte of the
// draft, and the count of characters holds the hidden characters of every text
// part and HTML part that goes out, because all of them go out. The markup of
// the HTML is not counted: it is not text that the user could read, and a draft
// with styles would always say that much is not shown.
//
// In a multipart/alternative the preview shows the last part that can be shown,
// as most mail clients do, also when that is a text part after the HTML part. Such
// a draft cannot come from the agent: create_draft always writes the text part
// first, and the agent cannot set the draft flag on another message.
func draftContent(data []byte) (sendContent, error) {
	parsed, err := mime.ParseMessage(bytes.NewReader(data), 0)
	if err != nil || parsed == nil || parsed.Incomplete {
		return sendContent{}, ErrDraftUnreadable
	}
	body, err := parsed.ShownText()
	if err != nil {
		return sendContent{}, ErrDraftUnreadable
	}
	content := sendContent{
		body: mime.CleanUntrusted(body),
		hash: contentHash(string(data)),
	}
	content.hidden, content.padding = draftUnseen(parsed)
	for _, att := range parsed.Attachments {
		content.attachments = append(content.attachments, att.Filename)
		content.types = append(content.types, att.ContentType)
	}
	return content, nil
}

// draftUnseen counts what the preview of a draft does not show of the text that
// goes out. hidden is the number of hidden characters in the text parts and the
// HTML parts. padding is the white space that the preview takes away from the
// text parts that it shows.
//
// A mail client shows only some of the parts (see mime.LayoutOf), but all of
// them go out, so the hidden characters of the part that the client does not
// show count too. The first text part and the first HTML part of the message are
// counted once, also when they are shown.
func draftUnseen(parsed *mime.Parsed) (hidden, padding int) {
	textShown, htmlShown := false, false
	for _, part := range parsed.Shown {
		hidden += mime.HiddenRunes(part.Text)
		if part.HTML {
			htmlShown = htmlShown || part.Text == parsed.HTML
			continue
		}
		textShown = textShown || part.Text == parsed.Text
		padding += paddingRunes(mime.CleanUntrusted(part.Text))
	}
	if !textShown {
		hidden += mime.HiddenRunes(parsed.Text)
	}
	if !htmlShown {
		hidden += mime.HiddenRunes(parsed.HTML)
	}
	return hidden, padding
}

// buildMessage builds a new message, a reply or a forward from c. A reply reads
// the headers of the original. A forward reads its text, and its attachments
// when c asks for them. forDraft keeps the Bcc header, for a draft.
//
// It also returns the attachments of the message, as mime.Build writes them, so
// a preview shows the names that are sent.
//
// A message with both a body and an HTML body is refused with ErrBodyAndHTML.
//
// The sender is the account: its address, with its display name.
func (s *Service) buildMessage(ctx context.Context, b mail.Backend, a *account.Account, c mail.Compose, forDraft bool) (*mail.RawMessage, []mail.OutgoingAttachment, error) {
	if c.Body != "" && c.HTMLBody != "" {
		return nil, nil, ErrBodyAndHTML
	}
	bc := mime.BuildContext{
		From:     mail.Address{Name: a.DisplayName, Email: a.Address},
		Self:     []string{selfAddress(a)},
		Now:      s.d.Now(),
		ForDraft: forDraft,
	}
	switch {
	case c.ReplyTo != nil && c.ForwardOf != nil:
		return nil, nil, mime.ErrReplyAndForward
	case c.ReplyTo != nil:
		orig, err := b.GetMessage(ctx, c.ReplyTo.Ref, mail.BodyOptions{Format: mail.BodyNone})
		if err != nil {
			return nil, nil, err
		}
		bc.Original = orig
	case c.ForwardOf != nil:
		orig, err := b.GetMessage(ctx, *c.ForwardOf, mail.BodyOptions{Format: mail.BodyText, MaxChars: maxForwardChars})
		if err != nil {
			return nil, nil, err
		}
		bc.Original = orig
		if c.IncludeOriginalAttachments {
			bc.OriginalAttachments, err = originalAttachments(ctx, b, *c.ForwardOf, orig.Attachments)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	msg, err := mime.Build(c, bc)
	if err != nil {
		return nil, nil, err
	}
	return msg, mime.OutgoingAttachments(c, bc), nil
}

// originalAttachments reads the attachments of the original of a forward. All
// together they may be at most 10 MB, the limit of mime.Build. Each read asks for
// at most what is left of the 10 MB, so a server that reports small sizes cannot
// make the service read more.
func originalAttachments(ctx context.Context, b mail.Backend, ref mail.Ref, infos []mail.AttachmentInfo) ([]mail.Attachment, error) {
	tooLarge := fmt.Errorf("%w: the attachments of the original are larger than 10 MB together", mail.ErrTooLarge)
	var listed int64
	for _, info := range infos {
		listed += max(info.Size, 0)
	}
	if listed > MaxAttachmentBytes {
		return nil, tooLarge
	}
	out := make([]mail.Attachment, 0, len(infos))
	var total int64
	for _, info := range infos {
		left := MaxAttachmentBytes - total
		if left <= 0 {
			return nil, tooLarge
		}
		att, err := b.GetAttachment(ctx, ref, info.ID, left)
		if err != nil {
			return nil, err
		}
		total += int64(len(att.Data))
		if total > MaxAttachmentBytes {
			return nil, tooLarge
		}
		out = append(out, *att)
	}
	return out, nil
}

// selfAddress returns the bare address of the account, without spaces.
func selfAddress(a *account.Account) string {
	return strings.TrimSpace(a.Address)
}

// ---------------------------------------------------------------- the payload

// sendRequest is a send request in its canonical form.
type sendRequest struct {
	// payload is what the user confirms: a canonical JSON of the request (see
	// sendPayload).
	payload []byte
	// compose is the message to build, read back from the payload, or nil for a
	// draft.
	compose *mail.Compose
	// draft is the draft to send, or empty.
	draft mail.Ref
}

// sendPayload is the stored form of a send request, version 1:
//
//	{"v":1,"compose":<the message or null>,"draft":<the draft ref or "">}
//
// The encoding is the same for the same request: the fields have a fixed order,
// and a list is always written, empty when there is none. mime.Build adds a new
// Message-ID and Date each time, so the built message cannot be the payload: it
// would never match on the second call.
type sendPayload struct {
	V       int             `json:"v"`
	Compose *composePayload `json:"compose"`
	Draft   string          `json:"draft"`
}

// composePayload is mail.Compose in the payload.
type composePayload struct {
	To                         []string            `json:"to"`
	Cc                         []string            `json:"cc"`
	Bcc                        []string            `json:"bcc"`
	Subject                    string              `json:"subject"`
	Body                       string              `json:"body"`
	HTMLBody                   string              `json:"html_body"`
	ReplyTo                    *replyPayload       `json:"reply_to"`
	ForwardOf                  *string             `json:"forward_of"`
	IncludeOriginalAttachments bool                `json:"include_original_attachments"`
	Attachments                []attachmentPayload `json:"attachments"`
}

type replyPayload struct {
	Ref string `json:"ref"`
	All bool   `json:"all"`
}

type attachmentPayload struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Data        []byte `json:"data"`
}

// newSendRequest checks a send request and returns its canonical form. Exactly
// one of c and draft must be set, a draft ref must not be empty, and the payload
// must be at most 15 MB.
//
// The message is built later from the Compose that is read back from the
// payload, not from c. So the first call, the second call and the approval page
// all build from the same request, even when c has text that JSON cannot keep
// as it is (invalid UTF-8).
func newSendRequest(c *mail.Compose, draft *mail.Ref) (*sendRequest, error) {
	p := sendPayload{V: sendPayloadVersion}
	switch {
	case c == nil && draft == nil:
		return nil, fmt.Errorf("%w: give a message or a draft to send", ErrInvalidRequest)
	case c != nil && draft != nil:
		return nil, fmt.Errorf("%w: give a message or a draft to send, not both", ErrInvalidRequest)
	case draft != nil && *draft == "":
		return nil, fmt.Errorf("%w: the draft ref is empty", ErrInvalidRequest)
	case c != nil:
		p.Compose = toComposePayload(*c)
	default:
		p.Draft = string(*draft)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("%w: the message cannot be stored", ErrInvalidRequest)
	}
	if len(data) > maxSendPayloadBytes {
		return nil, fmt.Errorf("%w: the message is larger than 15 MB, so it cannot be kept until the user answers. "+
			"Use a shorter text or smaller attachments", ErrInvalidRequest)
	}
	return decodeSendPayload(data)
}

// decodeSendPayload reads a send payload. It refuses another version, unknown
// fields, data after the JSON, and a payload with both or neither of a message
// and a draft.
func decodeSendPayload(data []byte) (*sendRequest, error) {
	bad := fmt.Errorf("%w: the send payload cannot be read", ErrInvalidRequest)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p sendPayload
	if err := dec.Decode(&p); err != nil {
		return nil, bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, bad
	}
	if p.V != sendPayloadVersion || (p.Compose == nil) == (p.Draft == "") {
		return nil, bad
	}
	req := &sendRequest{payload: data, draft: mail.Ref(p.Draft)}
	if p.Compose != nil {
		c := p.Compose.compose()
		req.compose = &c
	}
	return req, nil
}

// toComposePayload turns c into its payload form. Lists that are nil become
// empty, so nil and empty give the same payload.
func toComposePayload(c mail.Compose) *composePayload {
	list := func(in []string) []string {
		if in == nil {
			return []string{}
		}
		return in
	}
	p := &composePayload{
		To:                         list(c.To),
		Cc:                         list(c.Cc),
		Bcc:                        list(c.Bcc),
		Subject:                    c.Subject,
		Body:                       c.Body,
		HTMLBody:                   c.HTMLBody,
		IncludeOriginalAttachments: c.IncludeOriginalAttachments,
		Attachments:                make([]attachmentPayload, len(c.Attachments)),
	}
	if c.ReplyTo != nil {
		p.ReplyTo = &replyPayload{Ref: string(c.ReplyTo.Ref), All: c.ReplyTo.All}
	}
	if c.ForwardOf != nil {
		ref := string(*c.ForwardOf)
		p.ForwardOf = &ref
	}
	for i, a := range c.Attachments {
		data := a.Data
		if data == nil {
			data = []byte{}
		}
		p.Attachments[i] = attachmentPayload{Filename: a.Filename, ContentType: a.ContentType, Data: data}
	}
	return p
}

// compose turns the payload form back into a mail.Compose.
func (p *composePayload) compose() mail.Compose {
	c := mail.Compose{
		To:                         p.To,
		Cc:                         p.Cc,
		Bcc:                        p.Bcc,
		Subject:                    p.Subject,
		Body:                       p.Body,
		HTMLBody:                   p.HTMLBody,
		IncludeOriginalAttachments: p.IncludeOriginalAttachments,
	}
	if p.ReplyTo != nil {
		c.ReplyTo = &mail.ReplyRef{Ref: mail.Ref(p.ReplyTo.Ref), All: p.ReplyTo.All}
	}
	if p.ForwardOf != nil {
		ref := mail.Ref(*p.ForwardOf)
		c.ForwardOf = &ref
	}
	for _, a := range p.Attachments {
		c.Attachments = append(c.Attachments, mail.OutgoingAttachment{Filename: a.Filename, ContentType: a.ContentType, Data: a.Data})
	}
	return c
}

// ---------------------------------------------------------------- the preview

// previewOf makes the preview of a send from the built message: the envelope
// sender, every envelope recipient (so a Reply-To that a stranger set, the people
// that a reply to all adds, and the Bcc are all visible), the subject, the file
// names of the attachments and the start of the text (see previewBody). The
// subject and the text are cleaned of characters that a reader cannot see. The
// count of characters that are not shown and the hash cover the raw text that
// is sent, so what the cleaning takes away is counted, and a change in it is a
// changed message.
// Every value is valid UTF-8, so the stored preview reads back the same, and the
// preview of the same message built again is equal to it. The first call and
// the answer (and the approval page) all build it here, so samePreview compares
// two previews that were made in the same way.
func previewOf(a *account.Account, msg *mail.RawMessage, content sendContent) confirm.Preview {
	to := make([]string, len(msg.Recipients))
	var warnings []string
	for i, r := range msg.Recipients {
		to[i] = validText(r)
		if w := mime.AddressWarning(r); w != "" {
			warnings = append(warnings, validText(w))
		}
	}
	var names, types []string
	for _, name := range content.attachments {
		names = append(names, validText(name))
	}
	for _, mediaType := range content.types {
		types = append(types, previewAttachmentType(mediaType))
	}
	start, more := previewBody(content.body)
	recipientNames, namesMore := previewNames(msg.Names)
	return confirm.Preview{
		Account:         validText(a.Address),
		From:            validText(msg.From),
		To:              to,
		Names:           recipientNames,
		NamesMore:       namesMore,
		Subject:         previewSubject(msg.Data),
		BodyStart:       start,
		BodyMore:        more + content.hidden + content.padding,
		BodyHash:        contentHash(append(slices.Clone(msg.Names), content.hash)...),
		Count:           1,
		Attachments:     names,
		AttachmentTypes: types,
		Warnings:        warnings,
	}
}

// previewAttachmentType returns a media type as a preview shows it: cleaned, on
// one line, and cut to mime.MaxMediaTypeBytes. Only a draft that a person wrote
// can have a longer type, because mime.Build refuses one. A media type is ASCII,
// so its bytes and its characters are the same count.
func previewAttachmentType(mediaType string) string {
	line := oneLineText(mediaType)
	if short := firstRunes(line, mime.MaxMediaTypeBytes); len(short) < len(line) {
		return short + "..."
	}
	return line
}

// previewNames returns the display names of the recipients as a preview shows
// them, by position: cleaned, on one line, and cut to previewRecipientNameChars.
// It also returns how many characters they leave out. It returns nil when no
// recipient has a name.
//
// A name of the original of a reply is shown in the same way. What a recipient
// sees of a name is part of what the user approves.
func previewNames(names []string) ([]string, int) {
	if !slices.ContainsFunc(names, func(name string) bool { return name != "" }) {
		return nil, 0
	}
	out := make([]string, len(names))
	more := 0
	for i, name := range names {
		line := oneLineText(name)
		shown := firstRunes(line, previewRecipientNameChars)
		more += utf8.RuneCountInString(validText(name)) - utf8.RuneCountInString(shown)
		if len(shown) < len(line) {
			shown += "..."
		}
		out[i] = shown
	}
	return out, more
}

// previewBody returns what a preview shows of the cleaned text of a message: the
// first previewChars characters of the text after collapseSpace, and how many
// characters of it come after them.
//
// Collapsing the white space first means that padding cannot push the text out
// of the preview: 600 line breaks before the text become nothing. The count
// lets each channel say that the text goes on.
func previewBody(text string) (start string, more int) {
	text = collapseSpace(validText(text))
	start = firstRunes(text, previewChars)
	return start, utf8.RuneCountInString(text[len(start):])
}

// collapseSpace removes the white space at both ends of s and makes each run of
// white space inside it short:
//   - a run with two or more line breaks becomes one empty line ("\n\n");
//   - a run with one line break becomes "\n";
//   - any other run becomes one space.
//
// White space is what unicode.IsSpace says, so tabs, no-break spaces and the
// other wide spaces count. The line and paragraph separators (U+2028 and
// U+2029) count as line breaks. So each run gives at most two characters, and
// most of a preview of 500 characters is always text.
func collapseSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	breaks, inRun := 0, false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			inRun = true
			if r == '\n' || r == '\u2028' || r == '\u2029' {
				breaks++
			}
			continue
		}
		if inRun {
			switch {
			case breaks >= 2:
				b.WriteString("\n\n")
			case breaks == 1:
				b.WriteByte('\n')
			default:
				b.WriteByte(' ')
			}
			breaks, inRun = 0, false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// previewSubject returns the cleaned subject of a message.
func previewSubject(data []byte) string {
	m, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	return mime.CleanUntrusted(mime.DecodeHeaderValue(m.Header.Get("Subject")))
}

// samePreview reports whether a message built again is the message of the
// stored preview: the same sender, the same recipients with the same display
// names (compared without case of the address, and without order), the same
// subject, the same attachments with the same types (in order), the same start
// of the text, the same counts of what is not shown, the same warnings about the
// recipients (without order), and the same hash of what goes out. A preview
// stored without a hash does not match: the user is asked again.
func samePreview(stored, rebuilt confirm.Preview) bool {
	return stored.From == rebuilt.From &&
		stored.Subject == rebuilt.Subject &&
		stored.BodyStart == rebuilt.BodyStart &&
		stored.BodyMore == rebuilt.BodyMore &&
		stored.NamesMore == rebuilt.NamesMore &&
		stored.BodyHash == rebuilt.BodyHash &&
		slices.Equal(recipientSet(stored), recipientSet(rebuilt)) &&
		slices.Equal(stored.Attachments, rebuilt.Attachments) &&
		slices.Equal(stored.AttachmentTypes, rebuilt.AttachmentTypes) &&
		slices.Equal(addressSet(stored.Warnings), addressSet(rebuilt.Warnings))
}

// recipientSet returns each recipient of a preview as its address in lower case
// and its display name, sorted. A NUL cannot be in either, so the pair is exact.
func recipientSet(p confirm.Preview) []string {
	out := make([]string, len(p.To))
	for i, a := range p.To {
		out[i] = strings.ToLower(strings.TrimSpace(a))
		if i < len(p.Names) {
			out[i] += "\x00" + p.Names[i]
		}
	}
	slices.Sort(out)
	return out
}

// addressSet returns the strings in lower case, sorted. A warning about a
// recipient holds the address, so the warnings are compared in the same way as
// the addresses.
func addressSet(list []string) []string {
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = strings.ToLower(strings.TrimSpace(a))
	}
	slices.Sort(out)
	return out
}

// validText returns s with each run of invalid UTF-8 replaced by U+FFFD.
func validText(s string) string {
	return strings.ToValidUTF8(s, string(utf8.RuneError))
}

// firstRunes returns the first n characters of s, or s if it is not longer.
func firstRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// ---------------------------------------------------------------- known recipients

// recipientHashes returns the keyed hash of each address, each address once.
// The hash is HMAC-SHA-256 of the lower-cased address, with a key that is the
// HMAC-SHA-256 of knownRecipientsLabel under the server key (see
// secrets.Vault.DerivedServerKey). Without the server key, nobody can test an
// address against the stored hashes.
func (s *Service) recipientHashes(ctx context.Context, addresses []string) ([][]byte, error) {
	key, err := s.d.Vault.DerivedServerKey(ctx, knownRecipientsLabel)
	if err != nil {
		return nil, fmt.Errorf("service: read the server key: %w", err)
	}
	defer clear(key)

	seen := make(map[string]bool, len(addresses))
	hashes := make([][]byte, 0, len(addresses))
	for _, addr := range addresses {
		norm := strings.ToLower(strings.TrimSpace(addr))
		if seen[norm] {
			continue
		}
		seen[norm] = true
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(norm))
		hashes = append(hashes, h.Sum(nil))
	}
	return hashes, nil
}

// hasNewRecipient reports whether the account has never sent to one of the
// addresses.
func (s *Service) hasNewRecipient(ctx context.Context, acc access, addresses []string) (bool, error) {
	hashes, err := s.recipientHashes(ctx, addresses)
	if err != nil {
		return false, err
	}
	known, err := s.d.Store.KnownRecipients(ctx, acc.Principal.Tenant, acc.Account.ID, hashes)
	if err != nil {
		return false, fmt.Errorf("service: look up the known recipients: %w", err)
	}
	return slices.Contains(known, false), nil
}

// rememberRecipients records that the account has sent to the addresses. It
// runs after the outbox has accepted the message, also when the caller has left,
// and whether or not the new-recipient check is on (so turning it on later does
// not ask about people the account wrote to before). A failure is logged with a
// code: the next send to the address then asks again, which is the safe side.
func (s *Service) rememberRecipients(ctx context.Context, acc access, addresses []string) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	hashes, err := s.recipientHashes(wctx, addresses)
	if err == nil {
		err = s.d.Store.AddKnownRecipients(wctx, acc.Principal.Tenant, acc.Account.ID, hashes, s.d.Now())
	}
	if err != nil {
		s.d.Logger.Error("service: the recipients of a send were not recorded", "code", "known_recipients_write_failed")
	}
}

// ---------------------------------------------------------------- cancel and status

// CancelSend cancels a send. It needs Mail 4.
//
// A queued send is cancelled in its undo window. outbox.ErrTooLate means that it
// is being sent, was sent, or failed. A send that waits for the user is
// withdrawn (rejected); confirm.ErrNotPending means that it does not wait any
// more. A send of another account, or an id that does not exist, gives
// ErrSendNotFound.
func (s *Service) CancelSend(ctx context.Context, id account.AccountID, sendID string) error {
	if err := s.sendDeps(); err != nil {
		return err
	}
	acc, err := s.authorizeWrite(ctx, id, policy.ActSend, toolCancelSend)
	if err != nil {
		return err
	}
	t := acc.Principal.Tenant

	item, err := s.d.Outbox.Get(ctx, t, sendID)
	switch {
	case err == nil && item.Account == id:
		err = s.d.Outbox.Cancel(ctx, t, sendID)
		s.finish(ctx, acc, toolCancelSend, 1, nil, "", err)
		return err
	case err != nil && !isMissingItem(err):
		s.finish(ctx, acc, toolCancelSend, 1, nil, "", err)
		return err
	}

	// Not an outbox item of this account: it may be a send that waits for the
	// user. The agent may withdraw it. The result id says that the agent did, so
	// the status is "cancelled" and not "declined".
	if _, err = s.pendingSend(ctx, t, id, sendID); err == nil {
		err = s.d.Confirm.Transition(ctx, t, sendID, confirm.StatePending, confirm.StateRejected, cancelledResult)
	}
	s.finish(ctx, acc, toolCancelSend, 1, nil, "", err)
	return err
}

// SendStatus returns the status of a send. It needs Mail 1.
//
// The id may name an outbox item or an action that waits for the user. An
// action gives "pending_approval" (with the approval link when the user
// approves it on the web page, and without one when the user answers it in the
// chat), "sending" while the server carries it out, "declined", "cancelled" (the
// agent withdrew it), "expired", or, when it is done, the status of its outbox
// item. A send of another account, or an id that does not exist, gives
// ErrSendNotFound.
func (s *Service) SendStatus(ctx context.Context, id account.AccountID, sendID string) (*SendResult, error) {
	acc, err := s.authorize(ctx, id, policy.ActRead)
	if err != nil {
		return nil, err
	}
	if s.d.Outbox == nil || s.d.Confirm == nil {
		return nil, errors.New("service: the outbox and the confirm manager must be set up to read a send status")
	}
	t := acc.Principal.Tenant

	if res, err := s.outboxStatus(ctx, t, id, sendID); !errors.Is(err, ErrSendNotFound) {
		return res, err
	}
	p, err := s.pendingSend(ctx, t, id, sendID)
	if err != nil {
		return nil, err
	}
	switch p.State {
	case confirm.StatePending:
		res := &SendResult{Status: SendPendingApproval, SendID: p.ID}
		// Only the web page can approve an action of the approval mode. An
		// in-band action waits for the answer in the chat, so a link would lead
		// to a page that does not show it.
		if p.Mode == confirm.ModeApproval {
			res.ApprovalLink = s.approvalLink(ctx, p.ID)
		}
		return res, nil
	case confirm.StateApproved:
		return &SendResult{Status: SendSending, SendID: p.ID}, nil
	case confirm.StateRejected:
		if p.ResultID == cancelledResult {
			return &SendResult{Status: SendCancelled, SendID: p.ID}, nil
		}
		return &SendResult{Status: SendDeclined, SendID: p.ID}, nil
	case confirm.StateExpired:
		return &SendResult{Status: SendExpired, SendID: p.ID}, nil
	default: // done
		return s.outboxStatus(ctx, t, id, p.ResultID)
	}
}

// outboxStatus returns the result of an outbox item of the account, or
// ErrSendNotFound.
func (s *Service) outboxStatus(ctx context.Context, t account.TenantID, id account.AccountID, itemID string) (*SendResult, error) {
	item, err := s.d.Outbox.Get(ctx, t, itemID)
	switch {
	case err == nil && item.Account == id:
		return resultOf(item), nil
	case err == nil || isMissingItem(err):
		return nil, ErrSendNotFound
	default:
		return nil, err
	}
}

// pendingSend returns the send action of the account with this id, or
// ErrSendNotFound.
func (s *Service) pendingSend(ctx context.Context, t account.TenantID, id account.AccountID, pendingID string) (*confirm.Pending, error) {
	p, _, err := s.d.Confirm.Get(ctx, t, pendingID)
	switch {
	case errors.Is(err, confirm.ErrNotFound):
		return nil, ErrSendNotFound
	case err != nil:
		return nil, err
	case p.Account != id || p.Kind != confirm.KindSend:
		return nil, ErrSendNotFound
	}
	return p, nil
}

// isMissingItem reports whether an error of the outbox means that there is no
// such item: none with this id, or an id that cannot exist.
func isMissingItem(err error) bool {
	return errors.Is(err, outbox.ErrNotFound) || errors.Is(err, store.ErrInvalidID)
}
