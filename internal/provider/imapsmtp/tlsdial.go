package imapsmtp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/EmadMokhtar/email-mcp-go/internal/domain/account"
)

// CertificateUnknownError means the server showed a certificate that is not
// accepted. The user interface can offer to pin the certificate with
// FingerprintSHA256, but only in one case.
//
// Callers must offer "trust this certificate" only when Pinned is false and
// the error chain holds an x509.UnknownAuthorityError (use errors.As). Never
// offer it for a wrong pin (the certificate changed, which can be an attack),
// for a host name that does not match (x509.HostnameError), or for a
// certificate that has expired or is not valid yet (x509.CertificateInvalidError
// with the reason x509.Expired).
//
// A wrong pin is a different case. Only a reconnect of the account, after the
// user saw the old and the new fingerprint and confirmed, may change the pin:
// see Reason for what the check of the new certificate found.
//
// The name and the time are checked before the chain, on every platform. So
// an unknown authority means that the name matches and the time is valid.
type CertificateUnknownError struct {
	// Protocol says which server showed the certificate: "imap" or "smtp". An
	// empty value means "imap".
	Protocol string
	// Host is the server name the client connected to.
	Host string
	// FingerprintSHA256 is the lowercase hex SHA-256 of the DER bytes of the
	// leaf certificate that the server showed. When Pinned is true, this is
	// the certificate of the server now, not the pin.
	FingerprintSHA256 string
	// Pinned is true when a pin was set and the certificate did not match it.
	Pinned bool
	// Reason is the error from the certificate check without a pin: the name,
	// then the time, then the chain. When Pinned is false, it is why the
	// certificate was not accepted.
	//
	// When Pinned is true, the certificate was refused because it is not the
	// pinned one, and nothing else changes that. Reason is then the result of
	// the same check of the new certificate, made only so that a reconnect can
	// tell what the user may do: nil means that a known authority signs it for
	// the host and its time is valid.
	Reason error
}

// Unwrap returns Reason, so errors.As can find the x509 error.
func (e *CertificateUnknownError) Unwrap() error { return e.Reason }

// Error describes the problem. It holds the host name, the fingerprint and
// the reason from the certificate check only.
func (e *CertificateUnknownError) Error() string {
	protocol := e.Protocol
	if protocol == "" {
		protocol = protocolIMAP
	}
	switch {
	case e.Pinned:
		return fmt.Sprintf("%s: the certificate of %s does not match the pin (sha256 %s)", protocol, e.Host, e.FingerprintSHA256)
	case e.Reason != nil:
		return fmt.Sprintf("%s: the certificate of %s is not trusted (sha256 %s): %v", protocol, e.Host, e.FingerprintSHA256, e.Reason)
	default:
		return fmt.Sprintf("%s: the certificate of %s is not trusted (sha256 %s)", protocol, e.Host, e.FingerprintSHA256)
	}
}

// The protocols that CertificateUnknownError names.
const (
	protocolIMAP = "imap"
	protocolSMTP = "smtp"
)

// dialIMAP connects to the IMAP server, secures the connection as
// cfg.Server.IMAPSecurity says, and logs in.
//
// The rules:
//   - cfg.Server must pass MailServer.Validate before anything else happens.
//     So plain text is possible only on a local install and only to a loopback
//     host. For plain text, the address that the connection really reached
//     must be a loopback address too.
//   - TLS needs version 1.2 or newer.
//   - With STARTTLS the connection must be upgraded before LOGIN. If the
//     server does not support STARTTLS, or the upgrade fails, the dial fails.
//     There is no fall back to plain text.
//   - With cfg.Server.PinnedIMAPCert set, the certificate is accepted only if
//     its fingerprint matches. Without a pin, the certificate must be valid
//     for the host and chain to cfg.RootCAs (or the system roots).
//   - A certificate that is not accepted gives *CertificateUnknownError,
//     which errors.As can find in the returned error.
//
// cfg.DialTimeout and ctx limit the whole call: connect, TLS, greeting and
// login. The caller must close the returned client.
func dialIMAP(ctx context.Context, cfg Config) (*imapclient.Client, error) {
	client, _, err := dialWithConn(ctx, cfg)
	return client, err
}

// dialWithConn is dialIMAP, and it also returns the network connection under
// the client. A caller that must close the connection at once, whatever the
// client is doing, closes that connection and not the client: Client.Close
// waits for the reader of the client, and the reader can wait for the caller.
func dialWithConn(ctx context.Context, cfg Config) (*imapclient.Client, net.Conn, error) {
	cfg.withDefaults()
	if err := cfg.Server.Validate(cfg.Local); err != nil {
		return nil, nil, fmt.Errorf("imap: server settings: %w", err)
	}
	host := cfg.Server.IMAPHost
	addr := net.JoinHostPort(host, strconv.Itoa(cfg.Server.IMAPPort))

	ctx, cancel := context.WithTimeout(ctx, cfg.DialTimeout)
	defer cancel()

	dialer := net.Dialer{Timeout: cfg.DialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, connectError(fmt.Errorf("imap: connect: %w", err))
	}
	// From here, the end of ctx closes the connection. That also stops any
	// step that waits for the server. stop runs before cancel (defers run in
	// reverse order), so a successful dial is not closed by its own cancel.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	client, err := secureAndLogin(ctx, cfg, conn)
	if err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The step failed because the connection was closed. The timeout
			// or the cancel is the real cause.
			return nil, nil, fmt.Errorf("imap: dial: %w", ctxErr)
		}
		return nil, nil, err
	}
	if !stop() {
		// ctx ended after the login and closed the connection.
		_ = conn.Close()
		return nil, nil, fmt.Errorf("imap: dial: %w", ctx.Err())
	}
	return client, conn, nil
}

// secureAndLogin protects an open connection as the config says and logs in.
// On an error it does not close conn. The caller does.
func secureAndLogin(ctx context.Context, cfg Config, conn net.Conn) (*imapclient.Client, error) {
	host := cfg.Server.IMAPHost
	var client *imapclient.Client

	switch cfg.Server.IMAPSecurity {
	case account.SecurityTLS:
		tlsConfig := newTLSConfig(cfg, host)
		// The same protocol name that imapclient.DialTLS announces.
		tlsConfig.NextProtos = []string{"imap"}
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, setupError(fmt.Errorf("imap: tls handshake: %w", err))
		}
		client = imapclient.New(tlsConn, nil)

	case account.SecuritySTARTTLS:
		// NewStartTLS sends STARTTLS first, before any other command. It
		// fails if the server refuses or if the TLS handshake fails, and it
		// closes the connection then.
		var err error
		client, err = imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: newTLSConfig(cfg, host)})
		if err != nil {
			return nil, setupError(fmt.Errorf("imap: starttls: %w", err))
		}

	case account.SecurityPlain:
		// Validate looked at the text of the host name. Check the address that
		// the connection really reached, because a name such as "localhost"
		// can be changed to point at another machine.
		if !isLoopbackAddr(conn.RemoteAddr()) {
			return nil, errors.New("imap: a plain connection is allowed only to a loopback address")
		}
		client = imapclient.New(conn, nil)

	default:
		// Validate accepts only the three modes above.
		return nil, errors.New("imap: unknown security mode")
	}

	if err := client.WaitGreeting(); err != nil {
		return nil, endedError(client, err, fmt.Errorf("imap: greeting: %w", err))
	}
	if err := client.Login(cfg.Server.Username, cfg.Password.Reveal()).Wait(); err != nil {
		// The caller closes the connection at once. A LOGOUT is not needed
		// after a failed login, and no error from closing can hide this one.
		return nil, endedError(client, err, loginError(err))
	}
	return client, nil
}

// ErrAuthFailed means that the server refused the login: an IMAP NO answer to
// LOGIN (except the codes UNAVAILABLE and SERVERBUG, which say that the server
// is not working, and INUSE and LIMIT, which say that it is busy: see
// ErrServerBusy), or an SMTP reply 535 or 534 to AUTH. The user name, the
// password, or a setting of the account (an app password, IMAP access) is
// wrong. Callers check it with errors.Is. The error text stays as before, so it
// still holds no text of the server.
var ErrAuthFailed = errors.New("imapsmtp: the server refused the login")

// ErrServerBusy means that the IMAP server answered LOGIN with NO and the code
// INUSE or LIMIT (RFC 5530): another session holds the mailbox, or the user has
// too many connections. The password was not refused, so it does not match
// ErrAuthFailed. A later try may work. Callers check it with errors.Is.
var ErrServerBusy = errors.New("imapsmtp: the server is busy or has too many connections")

// ErrServerUnreachable means that no working connection to the mail server could
// be made: the connection was refused, the server closed it before the login
// ended, or the host was not found. Callers check it with errors.Is.
var ErrServerUnreachable = errors.New("imapsmtp: the mail server cannot be reached")

// ErrConnectionLost means that a logged-in connection ended during a call. The
// server may have done the command before that. Callers check it with errors.Is.
var ErrConnectionLost = errors.New("imapsmtp: the connection to the mail server was lost")

// connectionError marks err as a failure of the connection to the mail server.
// It matches kind with errors.Is, and it keeps the text and the chain of err.
//
// The mark is set in the places that know that err comes from that connection.
// The Go type of an error does not show this: a file error also holds a
// syscall.Errno, and a syscall.Errno is a net.Error.
type connectionError struct {
	kind error
	err  error
}

func (e *connectionError) Error() string { return e.err.Error() }

// Unwrap returns the marked error.
func (e *connectionError) Unwrap() error { return e.err }

// Is makes errors.Is(err, kind) true.
func (e *connectionError) Is(target error) bool { return target == e.kind }

// connectError marks the error of a connect to the mail server. A timeout
// matches context.DeadlineExceeded, also when the operating system gave it
// (ETIMEDOUT). A cancel is not a failure of the server, so it stays as it is.
// Any other error matches ErrServerUnreachable.
func connectError(err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &netErr) && netErr.Timeout():
		return &connectionError{kind: context.DeadlineExceeded, err: err}
	default:
		return &connectionError{kind: ErrServerUnreachable, err: err}
	}
}

// setupError marks the error of a TLS step after the connect. Only a network
// failure gets the mark of connectError.
//
// A TLS alert is not one: the server answered, and the TLS settings do not fit.
// crypto/tls gives an alert as a *net.OpError with the Op "remote error".
func setupError(err error) error {
	var opErr *net.OpError
	if !isNetworkError(err) || (errors.As(err, &opErr) && opErr.Op == "remote error") {
		return err
	}
	return connectError(err)
}

// endedError marks err when client has ended during a step of the login. stepErr
// is the error of that step as imapclient gave it. imapclient hides the network
// error of some failures, so the state of the client decides, as in
// connectionFailed. An answer of the server is not a failure of the connection.
func endedError(client *imapclient.Client, stepErr, err error) error {
	if isServerError(stepErr) || !isDead(client) {
		return err
	}
	return connectError(err)
}

// authError is a login that the server refused. It matches ErrAuthFailed and
// keeps its own text, which holds no text of the server.
type authError struct {
	text string
}

func (e *authError) Error() string { return e.text }

// Is makes errors.Is(err, ErrAuthFailed) true.
func (e *authError) Is(target error) bool { return target == ErrAuthFailed }

// loginError turns the error of a failed LOGIN into the error that callers
// see. The text is "imap: login failed", with the response code of the server
// in brackets when it sent one (for example "[AUTHENTICATIONFAILED]").
//
// It never repeats the free text of the server. Servers often put the user
// name or the mail address in that text, and logs must not hold addresses.
// A network failure keeps its error, because that text has no user data. A NO
// answer matches ErrAuthFailed, unless its code says that the server is not
// working (UNAVAILABLE, SERVERBUG) or that it is busy (INUSE, LIMIT: the
// error matches ErrServerBusy then).
func loginError(err error) error {
	var serverErr *imap.Error
	switch {
	case errors.As(err, &serverErr):
		text := "imap: login failed"
		if serverErr.Code != "" {
			text += " [" + string(serverErr.Code) + "]"
		}
		if serverErr.Type != imap.StatusResponseTypeNo {
			return errors.New(text)
		}
		switch serverErr.Code {
		case imap.ResponseCodeUnavailable, imap.ResponseCodeServerBug:
			return errors.New(text)
		case imap.ResponseCodeInUse, imap.ResponseCodeLimit:
			return fmt.Errorf("%s: %w", text, ErrServerBusy)
		}
		return &authError{text: text}
	case isNetworkError(err):
		return fmt.Errorf("imap: login failed: %w", err)
	default:
		return errors.New("imap: login failed")
	}
}

// newTLSConfig returns the TLS settings for a connection to the IMAP server
// host. The certificate is checked against PinnedIMAPCert.
//
// The standard certificate check is turned off, and verifyCertificate does
// the check instead. TLS calls it for every connection, also for a resumed
// session (VerifyPeerCertificate would be skipped then). It always gets the
// leaf certificate, which is needed for the pin and for
// CertificateUnknownError.
func newTLSConfig(cfg Config, host string) *tls.Config {
	return newPinnedTLSConfig(cfg, host, protocolIMAP, cfg.Server.PinnedIMAPCert)
}

// newSMTPTLSConfig is newTLSConfig for the SMTP server host. The certificate is
// checked against PinnedSMTPCert, with the same code.
func newSMTPTLSConfig(cfg Config, host string) *tls.Config {
	return newPinnedTLSConfig(cfg, host, protocolSMTP, cfg.Server.PinnedSMTPCert)
}

func newPinnedTLSConfig(cfg Config, host, protocol, pin string) *tls.Config {
	return &tls.Config{
		ServerName:         host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection checks the certificate
		VerifyConnection:   verifyCertificate(cfg, host, protocol, pin),
	}
}

// verifyCertificate returns the function that decides whether to trust the
// certificates of the server. protocol is "imap" or "smtp", and it goes into
// the error.
//
// With a pin, the leaf must have exactly that fingerprint, and nothing else
// makes it accepted. A leaf with another fingerprint is refused; the check
// without a pin still runs on it, only to fill the Reason of the error (see
// CertificateUnknownError). Without a pin, the leaf must be valid for host and
// chain to the root certificates.
func verifyCertificate(cfg Config, host, protocol, pin string) func(tls.ConnectionState) error {
	pin = strings.ToLower(strings.TrimSpace(pin))
	return func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return &CertificateUnknownError{Protocol: protocol, Host: host, Reason: errors.New("the server showed no certificate")}
		}
		leaf := state.PeerCertificates[0]
		sum := sha256.Sum256(leaf.Raw)
		fingerprint := hex.EncodeToString(sum[:])

		if pin != "" {
			if subtle.ConstantTimeCompare([]byte(fingerprint), []byte(pin)) != 1 {
				return &CertificateUnknownError{
					Protocol: protocol, Host: host, FingerprintSHA256: fingerprint, Pinned: true,
					Reason: checkWithoutPin(cfg, host, state),
				}
			}
			return nil
		}

		if err := checkWithoutPin(cfg, host, state); err != nil {
			return &CertificateUnknownError{Protocol: protocol, Host: host, FingerprintSHA256: fingerprint, Reason: err}
		}
		return nil
	}
}

// checkWithoutPin checks the leaf certificate of the server as a connection
// without a pin does: it must be valid for host now, and chain to cfg.RootCAs
// (or the system roots). It returns nil when the certificate passes, or the
// reason when it does not. The caller makes sure that the server showed a
// certificate.
//
// The name and the time are checked before the chain. The system verifier of
// macOS and Windows reports "unknown authority" for every self-signed
// certificate, also when the name is wrong or the certificate has expired.
// These checks give the same reason on every platform.
func checkWithoutPin(cfg Config, host string, state tls.ConnectionState) error {
	leaf := state.PeerCertificates[0]
	if err := leaf.VerifyHostname(host); err != nil {
		return err
	}
	if err := checkValidTime(leaf, time.Now()); err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	_, err := leaf.Verify(x509.VerifyOptions{
		DNSName:       host,
		Roots:         cfg.RootCAs, // nil means the system roots
		Intermediates: intermediates,
	})
	return asUnknownAuthority(leaf, err)
}

// maxServerCertLifetime is the longest validity that macOS accepts for a
// server certificate.
const maxServerCertLifetime = 825 * 24 * time.Hour

// asUnknownAuthority handles the long-lived certificate of a mail bridge. The
// macOS verifier refuses a self-signed certificate that is valid for more than
// maxServerCertLifetime. It does not answer "unknown authority", and Go gives
// an error without an x509 type. No authority signed such a certificate, so
// the answer here is x509.UnknownAuthorityError: the user may check the
// fingerprint and trust it. The text of err is kept.
//
// Go does not say which rule the certificate broke. So a long-lived self-signed
// certificate that also breaks another rule gets the same answer. An error with
// an x509 type stays as it is, and so does the error of a certificate that is
// not self-signed or not long-lived.
func asUnknownAuthority(leaf *x509.Certificate, err error) error {
	var (
		unknownAuthority x509.UnknownAuthorityError
		hostname         x509.HostnameError
		invalid          x509.CertificateInvalidError
		extension        x509.UnhandledCriticalExtension
		roots            x509.SystemRootsError
	)
	switch {
	case err == nil,
		errors.As(err, &unknownAuthority),
		errors.As(err, &hostname),
		errors.As(err, &invalid),
		errors.As(err, &extension),
		errors.As(err, &roots),
		!isSelfSigned(leaf),
		leaf.NotAfter.Sub(leaf.NotBefore) <= maxServerCertLifetime:
		return err
	}
	return fmt.Errorf("%w (%v)", x509.UnknownAuthorityError{Cert: leaf}, err)
}

// isSelfSigned reports whether cert names itself as its issuer and its own key
// made the signature.
func isSelfSigned(cert *x509.Certificate) bool {
	return bytes.Equal(cert.RawIssuer, cert.RawSubject) &&
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// checkValidTime returns an x509.CertificateInvalidError with the reason
// x509.Expired when now is outside the validity time of cert. That reason
// covers a certificate that has expired and one that is not valid yet.
func checkValidTime(cert *x509.Certificate, now time.Time) error {
	switch {
	case now.Before(cert.NotBefore):
		return x509.CertificateInvalidError{
			Cert:   cert,
			Reason: x509.Expired,
			Detail: fmt.Sprintf("current time %s is before %s", now.Format(time.RFC3339), cert.NotBefore.Format(time.RFC3339)),
		}
	case now.After(cert.NotAfter):
		return x509.CertificateInvalidError{
			Cert:   cert,
			Reason: x509.Expired,
			Detail: fmt.Sprintf("current time %s is after %s", now.Format(time.RFC3339), cert.NotAfter.Format(time.RFC3339)),
		}
	}
	return nil
}

// isLoopbackAddr reports whether a is a TCP address on the loopback network.
func isLoopbackAddr(a net.Addr) bool {
	tcp, ok := a.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}
