package mcpserver

// This file maps the errors of the lower layers to the text that the agent
// sees. Spec section 6.7: every problem is a tool result with isError set, and
// the text says what to do.
//
// The rules:
//   - An error is matched only with errors.Is and errors.As, never by its text.
//   - A known error gets a fixed text. The text of the error itself is not
//     passed on, because it can hold text from the mail server or an account
//     name. The only parts that are taken from a known error are fields that
//     the service filled for the agent: the reason and the link of a
//     *service.PermissionError, and the link of a *service.ReauthError.
//   - An unknown error becomes "internal error". Only its Go type is logged.
//   - Nothing here logs a tool error text.
//   - A text ends in one of three sentences. "Do not retry." is for an error
//     that nothing the agent can do will fix. "Do not retry until the user has
//     done this." is for an error that the user can fix, for example on the page
//     of a link in the text. "Do not repeat the same call." is for an error where
//     the text gives a next step, so the agent does the next step and not the
//     same call again.
//   - The text of mail.ErrTooLarge depends on the tool: a tool that builds a
//     message talks about its attachments, a read tool about the body.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/EmadMokhtar/email-mcp-go/internal/confirm"
	"github.com/EmadMokhtar/email-mcp-go/internal/domain/mail"
	"github.com/EmadMokhtar/email-mcp-go/internal/mime"
	"github.com/EmadMokhtar/email-mcp-go/internal/outbox"
	"github.com/EmadMokhtar/email-mcp-go/internal/policy"
	"github.com/EmadMokhtar/email-mcp-go/internal/provider/imapsmtp"
	"github.com/EmadMokhtar/email-mcp-go/internal/service"
	"github.com/EmadMokhtar/email-mcp-go/internal/signing"
)

// The three closing sentences of an error text (see the top of this file).
const (
	noRetry          = "Do not retry."
	noRetryUntilUser = "Do not retry until the user has done this."
	noRepeat         = "Do not repeat the same call."
)

// The codes of the failures. They are for the log and for tests. A code never
// holds text from an error.
const (
	codeInternal        = "internal_error"
	codePanic           = "panic"
	codeNotAuthorized   = "not_authorized"
	codePermission      = "permission"
	codeTokenScope      = "token_scope"
	codeRateLimit       = "rate_limit"
	codeNeedsReauth     = "needs_reauth"
	codeAccountNotFound = "account_not_found"
	codeBadArgument     = "bad_argument"
	codePartial         = "partial"
	codeStaleRef        = "stale_ref"
	codeNotFound        = "not_found"
	codeTooLarge        = "too_large"
	codeUnsupported     = "unsupported"
	codeNotADraft       = "not_a_draft"
	codeInvalidRequest  = "invalid_request"
	codeSendNotFound    = "send_not_found"
	codeBadToken        = "bad_token"
	codeTimeout         = "timeout"
	codeCanceled        = "canceled"
	codeStopping        = "stopping"
	// The codes of the write tools.
	codeConfirmation        = "confirmation"
	codeConfirmationExpired = "confirmation_expired"
	codePayloadChanged      = "payload_changed"
	codeNotPending          = "not_pending"
	codeLimit               = "limit"
	codeMoveToTrash         = "move_to_trash"
	codeDraftFrom           = "draft_from_mismatch"
	codeUserDraft           = "user_draft"
	codeNoTrashFolder       = "no_trash_folder"
	codeDraftQueued         = "draft_queued"
	codeDraftReplaced       = "draft_replaced"
	codeNoBody              = "no_body"
	codeBadMessage          = "bad_message"
	codeConflict            = "conflict"
	codeTooLate             = "too_late"
	codeBodyAndHTML         = "body_and_html"
	codeDraftUnreadable     = "draft_unreadable"
	codeHiddenAddress       = "hidden_address"
	codeInexactDomain       = "inexact_domain"
	// The codes of a mail server that refuses the account.
	codeAuthFailed         = "auth_failed"
	codeCertificateChanged = "certificate_changed"
	codeServerBusy         = "server_busy"
	codeServerUnreachable  = "server_unreachable"
	codeConnectionLost     = "connection_lost"
)

// accountReconnect is how an error text names the two ways in which the user
// reconnects an account: the Reconnect link of the web pages, and the command
// for a computer without a browser. Every account has the link, on the accounts
// page and on its settings page. Only the user can reconnect: no tool does it.
const accountReconnect = "with the Reconnect link of the account on the email-mcp accounts page or on its " +
	"settings page, or with `email-mcp account reconnect <id>`"

// accountTest is how an error text names the command that tests an account.
// A test that works marks an account that needed to be reconnected as
// connected again, so it is enough when the password did not change.
const accountTest = "`email-mcp account test <id>`"

// accountID says what <id> is in the commands of a text.
const accountID = "<id> is the account id of this call."

// toolFailure is the error that a handler wrapper gives to the SDK. The SDK
// puts its text in a tool result with isError set. It has no structured
// content, so a client cannot mistake a failure for an empty result.
type toolFailure struct {
	// text is what the agent sees.
	text string
	// code names the kind of failure, for the log.
	code string
}

func (f *toolFailure) Error() string { return f.text }

// failure returns a toolFailure.
func failure(code, text string) *toolFailure { return &toolFailure{text: text, code: code} }

// The failures that no error maps to.
var (
	errInternal      = failure(codeInternal, "internal error")
	errNotAuthorized = failure(codeNotAuthorized, "not authorized")
)

// argError means that an argument of a tool call is wrong in a way that the JSON
// schema cannot show, for example a time that is not RFC 3339. The handler
// creates it with fixed text, never with text from the caller.
type argError struct {
	arg  string // the name of the argument
	hint string // how to write it
}

func (e *argError) Error() string { return "argument " + e.arg + " is not valid" }

// toolError maps an error from the service or a mail backend to the failure that
// the agent sees. tool is the name of the tool that failed. It never returns
// nil.
func toolError(tool string, err error) *toolFailure {
	var (
		ready  *toolFailure
		perm   *service.PermissionError
		rate   *policy.RateLimitError
		reauth *service.ReauthError
		arg    *argError
		cert   *imapsmtp.CertificateUnknownError
		draft  *service.DraftReplaceError
	)
	msgFail, isMsg := messageFailure(err)
	switch {
	case errors.As(err, &ready): // a handler made the failure itself
		return ready
	case errors.As(err, &perm):
		return permissionFailure(perm)
	case errors.As(err, &rate):
		return rateLimitFailure(rate)
	case errors.As(err, &reauth):
		return reauthFailure(reauth.Link)
	case errors.Is(err, service.ErrNeedsReauth): // an error without the typed link
		return reauthFailure("")
	case errors.Is(err, service.ErrNoPrincipal):
		return errNotAuthorized
	case errors.Is(err, service.ErrStopping):
		return failure(codeStopping, "email-mcp is stopping, so nothing was sent or changed, and an action that waits "+
			"for approval still waits. The user must start email-mcp again. "+noRetryUntilUser)
	case errors.Is(err, service.ErrAccountNotFound):
		return failure(codeAccountNotFound,
			"There is no such account. Call list_accounts and use one of its account ids. "+noRepeat)
	case errors.As(err, &arg):
		return failure(codeBadArgument, fmt.Sprintf("The argument %q is not valid. %s %s", arg.arg, arg.hint, noRepeat))
	// A partial change can wrap the error that stopped it, so it comes before the
	// errors below. The ref is one that email-mcp made, so the text may hold it.
	case errors.As(err, &draft):
		return failure(codePartial, "The new version was saved with the ref "+string(draft.NewRef)+", but the old version "+
			"may still be in the Drafts folder. Use the new ref. Search the folder @drafts, and discard the old version "+
			"with discard_draft if it is there. "+noRepeat)
	case errors.Is(err, mail.ErrPartial):
		return failure(codePartial, "The change was made in part or in full before an error stopped it, "+
			"so the refs may have changed. Search again to see the current state. "+noRepeat)
	// The mail server refuses the account. These come after mail.ErrPartial: a
	// change that was made in part must be reported as such.
	case errors.Is(err, imapsmtp.ErrAuthFailed):
		return failure(codeAuthFailed, "The mail server refused the stored login of this account: the password or "+
			"the app password may have been changed or revoked. Ask the user to reconnect the account with the new "+
			"password, "+accountReconnect+". If the password did not change, "+accountTest+" marks the account as "+
			"connected again once the server accepts it. "+accountID+" "+noRetryUntilUser)
	case errors.As(err, &cert) && cert.Pinned:
		return failure(codeCertificateChanged, "The mail server showed a certificate that is not the one that the "+
			"user trusted for this account. It may have changed (some local mail servers make a new one when they "+
			"are installed again), or someone may be between this program and the server. Ask the user to reconnect "+
			"the account, "+accountReconnect+": it shows the old and the new certificate, and the user decides. "+
			accountID+" "+noRetryUntilUser)
	case errors.Is(err, imapsmtp.ErrServerBusy):
		return failure(codeServerBusy, "The mail server is busy, or has too many connections for this account "+
			"(for example from other mail programs). Try again later.")
	case errors.Is(err, mail.ErrRefStale):
		return failure(codeStaleRef, "The message ref is out of date: the message may have been moved or deleted. "+
			"Search again to get a fresh ref. "+noRepeat)
	case errors.Is(err, mail.ErrNotFound):
		return failure(codeNotFound, "The message, folder or attachment was not found. "+
			"Check the ref, the folder name or the attachment id, and search again if the ref is old. "+noRepeat)
	case errors.Is(err, mail.ErrTooLarge):
		return tooLargeFailure(tool)
	case errors.Is(err, mail.ErrUnsupported):
		return failure(codeUnsupported, "This account or mail server does not support this operation. "+noRetry)
	// The errors of a message that cannot be built come after mail.ErrTooLarge:
	// the read path wraps mime.ErrHTMLTooComplex in mail.ErrTooLarge, and a read
	// tool must give the advice for a read (body_format "none").
	case isMsg:
		return msgFail
	// ErrUserDraft, ErrDraftQueued, ErrDraftReplaced, ErrNoBody, ErrNoTrashFolder,
	// ErrNotADraft, ErrBodyAndHTML, ErrDraftUnreadable, ErrHiddenAddress and
	// ErrInexactDomain match ErrInvalidRequest too, so they come first.
	case errors.Is(err, service.ErrUserDraft):
		return failure(codeUserDraft, "email-mcp has no record that it saved this draft as it is now: the user wrote it or "+
			"changed it, or an older version of email-mcp saved it. So update_draft does not change it. Nothing was "+
			"changed. Tell the user what you would change. "+noRepeat)
	case errors.Is(err, service.ErrDraftQueued):
		return failure(codeDraftQueued, "This draft waits to be sent, or is being sent, and its old text would still go "+
			"out. Nothing was changed. To change it, cancel the send with cancel_send first. "+noRepeat)
	case errors.Is(err, service.ErrDraftReplaced):
		return failure(codeDraftReplaced, "update_draft replaced this draft with a new version, so its old text does not "+
			"go out. Nothing was sent. Send the new ref that update_draft returned, or search the folder @drafts for "+
			"the new version. "+noRepeat)
	case errors.Is(err, service.ErrNoBody):
		return failure(codeNoBody, "Give body or html_body: the new version replaces the whole draft, so its text would "+
			"be gone. Nothing was changed. Read the draft with get_message first. "+noRepeat)
	case errors.Is(err, service.ErrNoTrashFolder):
		return failure(codeNoTrashFolder, "This account has no Trash folder that email-mcp can find, so the old version of "+
			"the draft has no place to go. Nothing was changed. Tell the user. "+noRepeat)
	case errors.Is(err, service.ErrHiddenAddress):
		return failure(codeHiddenAddress, "An address in to, cc or bcc (or an address that a reply adds from the "+
			"original message) has a character that is hidden or changes how text is shown, for example U+3164 or a "+
			"zero width space. The user could not see the exact address, so nothing was sent and the user was not "+
			"asked. Use the plain address. "+noRepeat)
	case errors.Is(err, service.ErrInexactDomain):
		return failure(codeInexactDomain, "An address in to, cc or bcc (or an address that a reply adds from the "+
			"original message) has a domain outside ASCII with no exact ASCII form: for example full-width letters or "+
			"capital letters, which change when the domain is encoded. The user could not check where the message "+
			"goes, so nothing was sent and the user was not asked. Write the domain in lower case with its usual "+
			"letters. When a reply to all brought in the address, send a plain reply and name the other people in cc. "+noRepeat)
	case errors.Is(err, service.ErrBodyAndHTML):
		return failure(codeBodyAndHTML, "Give body or html_body, not both: the text part of the message is made from "+
			"the HTML. "+noRepeat)
	case errors.Is(err, service.ErrDraftUnreadable):
		return failure(codeDraftUnreadable, "The draft cannot be read in full, so the user cannot see all of it before "+
			"it is sent. Write a new message instead. "+noRepeat)
	case errors.Is(err, service.ErrNotADraft):
		return notADraftFailure(tool)
	case errors.Is(err, service.ErrInvalidRequest):
		return failure(codeInvalidRequest, "The request is not valid. Check the arguments against the description of the tool. "+noRepeat)
	case errors.Is(err, service.ErrSendNotFound):
		return failure(codeSendNotFound, "No send with this id for this account. Check the send id. "+noRepeat)
	case errors.Is(err, confirm.ErrStateInvalid), errors.Is(err, confirm.ErrNotFound):
		return failure(codeConfirmation, "The confirmation is not valid: its request state was changed, or it belongs to "+
			"another request. Nothing was done. Call the tool again to ask the user again. "+noRepeat)
	case errors.Is(err, confirm.ErrStateExpired):
		return failure(codeConfirmationExpired, "The confirmation has expired: the user must answer within 10 minutes. "+
			"Nothing was done. Call the tool again to ask the user again. "+noRepeat)
	case errors.Is(err, confirm.ErrPayloadChanged):
		return failure(codePayloadChanged, "The request is not the one that the user was asked about: the arguments "+
			"changed, or the message built again is different. Nothing was done. Call the tool again to ask the user again. "+noRepeat)
	case errors.Is(err, confirm.ErrNotPending):
		return failure(codeNotPending, "The action no longer waits for the user: it was carried out, declined or cancelled, "+
			"or it expired. Check a send with get_send_status. "+noRepeat)
	case errors.Is(err, service.ErrLimit):
		return failure(codeLimit, "A limit of this account does not allow this request as it is: too many recipients in "+
			"one message, more messages than the Trash limit of a day, or a limit of 0. Use fewer recipients or messages, "+
			"or ask the user to change the limits in the email-mcp settings. "+noRepeat)
	case errors.Is(err, service.ErrMoveToTrash):
		return moveToTrashFailure(tool)
	case errors.Is(err, service.ErrDraftNotFromAccount):
		return failure(codeDraftFrom, "The draft is not from the address of this account, so it is not sent. "+
			"Send a draft that this account saved, or write a new message. "+noRepeat)
	case errors.Is(err, outbox.ErrTooLate):
		return failure(codeTooLate, "It is too late to cancel: the message is being sent, was sent, or failed. "+
			"Check it with get_send_status. "+noRepeat)
	case errors.Is(err, mail.ErrConflict):
		return failure(codeConflict, "The folder or tag already exists, or the change conflicts with the current state. "+
			"List the folders or tags to see the current state. "+noRepeat)
	case errors.Is(err, signing.ErrInvalid), errors.Is(err, signing.ErrExpired):
		return failure(codeBadToken, "The page token or cursor is not valid, or it has expired. "+
			"Start again without it, and pass a token or cursor back only as the tool gave it. "+noRepeat)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return failure(codeTimeout, "The mail server did not answer in time. Try again later.")
	case errors.Is(err, context.Canceled):
		return failure(codeCanceled, "The request was cancelled.")
	// These come after the timeout: a lost connection can also have timed out,
	// and a timeout has its own text.
	case errors.Is(err, imapsmtp.ErrServerUnreachable):
		return failure(codeServerUnreachable, "Could not connect to the mail server of this account: the server "+
			"refused the connection or closed it at once, or the host was not found. Ask the user to check this. If "+
			"the account uses a local mail program such as Proton Mail Bridge, it must be running. Otherwise check "+
			"the network, and the host names and ports of the account. "+accountTest+" tests the connection. "+
			accountID+" "+noRetryUntilUser)
	case errors.Is(err, imapsmtp.ErrConnectionLost):
		return failure(codeConnectionLost, "The connection to the mail server was lost during this call. A change may "+
			"or may not have been made, so check the current state before you repeat a change. Try again later.")
	default:
		return errInternal
	}
}

// permissionFailure builds the text for a refused permission. The reason is a
// sentence that the policy wrote for the agent. It names the account and the
// level that the action needs.
func permissionFailure(p *service.PermissionError) *toolFailure {
	reason := strings.TrimSpace(mime.CleanUntrusted(p.Decision.Reason))
	if reason == "" {
		reason = "This action is not allowed."
	}
	switch {
	case p.TokenLimited:
		return failure(codeTokenScope, reason+" The access token does not allow this action. "+noRetry)
	case p.Link != "":
		return failure(codePermission, reason+" The user can change the level at "+p.Link+". "+noRetryUntilUser)
	default:
		return failure(codePermission, reason+" The user can change the level in the email-mcp settings. "+noRetryUntilUser)
	}
}

// tooLargeFailure builds the text for mail.ErrTooLarge. A tool that builds a
// message gets it for its attachments or for a saved draft. A read tool gets it
// for an attachment or a body that is too large to return.
func tooLargeFailure(tool string) *toolFailure {
	if buildsMessage(tool) {
		return failure(codeTooLarge, "The message is too large: the attachments may be at most 10 MB together "+
			"(new and forwarded), and a saved draft at most 25 MB. Use smaller or fewer attachments. "+noRepeat)
	}
	return failure(codeTooLarge, "The content is too large to return. An attachment may be at most 10 MB. "+
		`For a message, ask for body_format "none", or read the body in parts with max_chars and offset. `+noRepeat)
}

// notADraftFailure builds the text for service.ErrNotADraft, which a send of a
// saved draft and a change of a draft both give.
func notADraftFailure(tool string) *toolFailure {
	if tool == toolUpdateDraft {
		return failure(codeNotADraft, "The message is not a draft, so it was not changed. "+
			"Search the folder @drafts for the draft. "+noRepeat)
	}
	return failure(codeNotADraft, "The message is not a draft, so it is not sent. "+
		"Send a saved draft, or write a new message. "+noRepeat)
}

// moveToTrashFailure builds the text for service.ErrMoveToTrash. create_folder
// gets it for a parent that is Trash or inside Trash, and a move for a target
// that is Trash or inside Trash.
func moveToTrashFailure(tool string) *toolFailure {
	if tool == toolCreateFolder {
		return failure(codeMoveToTrash, "create_folder cannot make a folder inside Trash: mail in it is deleted "+
			"when Trash is emptied. Choose another parent. To delete mail, use trash_messages, which asks the user "+
			"when the account wants it. "+noRepeat)
	}
	return failure(codeMoveToTrash, "move_messages cannot move mail to Trash or to a folder inside Trash. "+
		"Use trash_messages, which asks the user when the account wants it. "+noRepeat)
}

// buildsMessage reports whether a tool builds a message from a MessageIn input.
func buildsMessage(tool string) bool {
	return tool == toolSendMessage || tool == toolCreateDraft || tool == toolUpdateDraft
}

// messageErrors are the errors of mime.Build that mean the message cannot be
// built as the request asks, with the text for each. mime.ErrNoOriginal is not
// here: the service always gives the original, so it is an internal error.
var messageErrors = []struct {
	err  error
	text string
}{
	// ErrNonASCIILocalPart matches ErrInvalidAddress too, so it comes first.
	{mime.ErrNonASCIILocalPart, "An address in to, cc or bcc has characters outside ASCII before the @. That part has " +
		"no ASCII form, so the user could not tell it from a look-alike. Only a reply can reach such an address, " +
		"or a new version of a draft that has the address already, and the user is always asked."},
	{mime.ErrInvalidAddress, "An address is not valid, or it cannot be sent as it is (for example a quoted name before " +
		"the @, or an IP address after it). Check to, cc and bcc."},
	{mime.ErrNoRecipients, "The message has no recipients. Give at least one address in to, cc or bcc."},
	{mime.ErrHeaderInjection, "A value that goes into a header (an address, the subject or an attachment file name) " +
		"has a line break or a NUL character. Remove it."},
	{mime.ErrReplyAndForward, "A message cannot be a reply and a forward. Give reply_to or forward_of, not both."},
	{mime.ErrInvalidContentType, fmt.Sprintf("The content type of an attachment is not valid. Use one type such as "+
		"application/pdf: not multipart, at most %d bytes long, and with no charset other than UTF-8. For a longer "+
		"type, leave content_type out or use application/octet-stream.", mime.MaxMediaTypeBytes)},
	{mime.ErrHTMLTooComplex, "The HTML body is too complex to make its text form. Use simpler HTML, " +
		"or send a plain text body instead."},
	{mime.ErrInvalidFilename, "An attachment file name has a character that hides or reorders text (for example " +
		"U+202E, or a zero width space). Use a plain file name."},
	{mime.ErrHiddenText, "The subject, the body or a display name has a character that a reader cannot see, or that " +
		"reorders text (for example a zero width space, a tag character, U+202E, or a direction mark such as LRM, RLM " +
		"or ALM). The user could not see it, so it is not sent. Remove it. Emoji and the letters of any language are fine."},
	{mime.ErrEmptyHTML, "Nothing is left of the HTML body: images, styles, comments and hidden text do not go out, " +
		"and the body has nothing else. Give the text of the message."},
}

// messageFailure returns the failure for one of messageErrors, and true. For any
// other error it returns nil and false.
func messageFailure(err error) (*toolFailure, bool) {
	for _, m := range messageErrors {
		if errors.Is(err, m.err) {
			return failure(codeBadMessage, m.text+" "+noRepeat), true
		}
	}
	return nil, false
}

// rateLimitFailure builds the text for a reached limit. The text of a
// *policy.RateLimitError is a fixed sentence with the kind of limit and the
// wait, and it names no account.
func rateLimitFailure(r *policy.RateLimitError) *toolFailure {
	return failure(codeRateLimit, r.Error())
}

// reauthFailure builds the text for an account that must be reconnected. link is
// the field of the *service.ReauthError, or empty. All text of the error itself
// is left out.
//
// The text names the reconnect, which saves a new password and keeps the
// account, and the account test, which is enough when the password did not
// change (the server refused it for a short time).
func reauthFailure(link string) *toolFailure {
	text := "The account needs to be reconnected: the mail server refused its stored login. Ask the user to " +
		"reconnect the account with its new password: with the Reconnect link of the account on the email-mcp " +
		"accounts page or on its settings page"
	if link != "" {
		text += " (" + link + ")"
	}
	text += ", or with `email-mcp account reconnect <id>`. If the password did not change, " + accountTest +
		" marks the account as connected again once the server accepts it. " + accountID
	return failure(codeNeedsReauth, text+" "+noRetryUntilUser)
}
