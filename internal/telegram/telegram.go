// Package telegram is the one interface through which gramDAV talks to
// Telegram. Every Telegram call goes through [Network] and [Client], so that
// tests can replace Telegram with the in-memory fake in
// gramdav/internal/telegram/fake; the real implementation over gotd/td is in
// gramdav/internal/telegram/gotd.
//
// The interface is deliberately close to Telegram's own methods, so that the
// gotd implementation stays a thin translation and every decision (waiting
// out a flood wait, switching Workers, refreshing a file reference) is made
// by gramDAV, not hidden in a library:
//
//   - Flood waits come back as *[FloodWaitError] with their duration; nothing
//     here sleeps or retries.
//   - A lost authorization (session revoked, account banned) comes back as
//     *[AuthLostError], and [ConnectOptions.OnAuthLost] is called once.
//   - An expired file reference comes back as [ErrFileReferenceExpired].
//   - Any other Telegram error is an *[RPCError].
//
// Uploads are sent part by part ([Client.SaveFilePart]) and then posted as a
// document message ([Client.SendDocument]); [Upload] does both for a stream.
// Downloads are aligned blocks of at most 1 MiB ([Client.GetFile]); see
// [CheckGetFile] for the alignment rules.
//
// Access hashes and file references are per account: a [Channel] or
// [Document] obtained by one Worker must not be used by another. A Worker
// reads another Worker's upload by fetching the message with its own channel
// access hash ([Client.GetMessages]).
package telegram

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Network connects Telegram accounts. All accounts share the api_id and
// api_hash the Network was made with.
type Network interface {
	// Connect connects one account whose session lives in s. The session is
	// loaded before anything else: if s.LoadSession fails, Connect returns
	// that error, so an undecryptable session never turns into a new,
	// unauthorized one. With no session (ErrNoSession) the client is not
	// logged in; use [Client.Login].
	Connect(ctx context.Context, s SessionStorage, o ConnectOptions) (Client, error)
}

// ConnectOptions tune one connection.
type ConnectOptions struct {
	// OnAuthLost, if set, is called once when the account turns out to have
	// lost its authorization: its session was revoked or expired, or the
	// account was banned or deleted. It may be called on another goroutine,
	// also when no call is in flight. Calls made after it return
	// *AuthLostError.
	OnAuthLost func(*AuthLostError)
	// DownloadConnections is how many connections GetFile requests go
	// over (gotd's FilePoolSize, per data center); requests beyond them
	// wait for one. 0 means the library's default.
	DownloadConnections int
}

// SessionStorage keeps one account's session: the key that gives full access
// to the account. gramDAV stores it encrypted with the master key.
type SessionStorage interface {
	// LoadSession returns the stored session, or ErrNoSession if there is
	// none. Any other error stops the connection.
	LoadSession(ctx context.Context) ([]byte, error)
	// StoreSession replaces the stored session. Empty data deletes it.
	StoreSession(ctx context.Context, data []byte) error
}

// ErrNoSession is returned by SessionStorage.LoadSession when nothing is
// stored.
var ErrNoSession = errors.New("no Telegram session stored")

// Client is one connected Telegram account. Its methods are safe for
// concurrent use.
type Client interface {
	// Login signs the account in interactively, asking p for the phone
	// number, the login code and, if the account has one, its two-step
	// verification password. Only existing user accounts can log in
	// (ADR-0001): an unregistered number is refused, never signed up. The
	// session is saved to the client's SessionStorage.
	Login(ctx context.Context, p Prompter) error

	// Self returns who the account is and its upload limit, as Telegram's
	// client configuration says now.
	Self(ctx context.Context) (Account, error)

	// CreateChannel creates a private broadcast channel owned by this
	// account.
	CreateChannel(ctx context.Context, title string) (Channel, error)
	// ExportInvite returns an invite link to ch.
	ExportInvite(ctx context.Context, ch Channel) (string, error)
	// JoinChannel joins the channel an invite link points to and returns it
	// as this account sees it. Joining a channel the account is already in
	// succeeds.
	JoinChannel(ctx context.Context, invite string) (Channel, error)
	// PromoteAdmin makes the member userID an admin of ch who can post,
	// edit and delete messages and invite users. It succeeds if userID
	// already is an admin. Telegram only lets the creator do this for new
	// admins.
	PromoteAdmin(ctx context.Context, ch Channel, userID int64) error

	// SaveFilePart uploads one part of a file (upload.saveBigFilePart, or
	// upload.saveFilePart when p.Big is false).
	SaveFilePart(ctx context.Context, p FilePart) error
	// SendDocument posts an uploaded file to ch as a document message and
	// returns the message.
	SendDocument(ctx context.Context, ch Channel, f UploadedFile) (Message, error)
	// GetMessages fetches up to MaxMessagesPerCall messages of ch by ID. The
	// result has one Message per id, in the same order; a message that is
	// gone, or holds no document, has a nil Document.
	GetMessages(ctx context.Context, ch Channel, ids []int) ([]Message, error)
	// GetFile reads limit bytes of doc at offset. Both must follow
	// Telegram's alignment rules (see CheckGetFile). Fewer bytes come back
	// at the end of the file, none past it.
	GetFile(ctx context.Context, doc Document, offset int64, limit int) ([]byte, error)
	// DeleteMessages deletes up to MaxMessagesPerCall messages of ch.
	// Deleting a message that is already gone is not an error.
	DeleteMessages(ctx context.Context, ch Channel, ids []int) error

	// Close disconnects. The client cannot be used afterwards.
	Close() error
}

// Prompter asks the person logging in. Nothing it returns is stored.
type Prompter interface {
	Phone(ctx context.Context) (string, error)
	Code(ctx context.Context) (string, error)
	Password(ctx context.Context) (string, error)
}

// Account describes a logged-in account.
type Account struct {
	UserID  int64
	Bot     bool
	DC      int
	Premium bool
	// UploadMaxParts is the number of PartSize parts one uploaded file may
	// have, from upload_max_fileparts_default or _premium in Telegram's
	// client configuration. 0 if Telegram did not say.
	UploadMaxParts int
}

// Channel is a channel as one account sees it.
type Channel struct {
	ID int64
	// AccessHash belongs to the account that obtained it.
	AccessHash int64
}

// Message is a channel message.
type Message struct {
	ID int
	// Document is nil if the message does not exist or holds no document.
	Document *Document
}

// Document is a file attached to a message, as one account sees it.
type Document struct {
	ID int64
	// AccessHash and FileReference belong to the account that fetched the
	// message. A file reference expires after some time (between 35 minutes
	// and 7.5 hours in the prototype); fetch the message again for a new one.
	AccessHash    int64
	FileReference []byte
	// DC is the data center that stores the file.
	DC   int
	Size int64
}

// FilePart is one part of a file being uploaded.
type FilePart struct {
	// FileID is chosen by the uploader at random and names the file until
	// SendDocument.
	FileID int64
	// Part numbers start at 0.
	Part int
	// TotalParts is the number of parts, or -1 while it is not yet known
	// (big files only). The last part of a stream of unknown length carries
	// the real number.
	TotalParts int
	// Big selects upload.saveBigFilePart, which Telegram wants for files
	// over 10 MiB and gramDAV uses for streams of unknown length.
	Big   bool
	Bytes []byte
}

// UploadedFile names a file whose parts have all been saved.
type UploadedFile struct {
	ID    int64
	Parts int
	Big   bool
	// Name is the file name the document message carries.
	Name string
}

const (
	// PartSize is the size of every upload part but the last.
	PartSize = 512 << 10
	// SmallFileLimit is the largest file Telegram accepts as small parts.
	SmallFileLimit = 10 << 20
	// MaxMessagesPerCall is how many message IDs one GetMessages or
	// DeleteMessages call may carry.
	MaxMessagesPerCall = 100
	// MaxGetFileLimit is the largest GetFile limit, and the boundary a
	// request must not cross.
	MaxGetFileLimit = 1 << 20
	// getFileAlign is the alignment of GetFile offsets and limits.
	getFileAlign = 4 << 10
)

// CheckGetFile reports whether Telegram accepts a GetFile request for limit
// bytes at offset: offset and limit are multiples of 4 KiB, limit divides
// 1 MiB, and the request does not cross a 1 MiB boundary. Requesting a block
// of size limit at a multiple of limit always qualifies; crop what you do not
// need afterwards.
func CheckGetFile(offset int64, limit int) error {
	switch {
	case offset < 0 || offset%getFileAlign != 0:
		return &RPCError{Code: 400, Type: "OFFSET_INVALID"}
	case limit <= 0 || limit%getFileAlign != 0 || MaxGetFileLimit%limit != 0:
		return &RPCError{Code: 400, Type: "LIMIT_INVALID"}
	case offset/MaxGetFileLimit != (offset+int64(limit)-1)/MaxGetFileLimit:
		return &RPCError{Code: 400, Type: "LIMIT_INVALID"}
	}
	return nil
}

// FloodWaitError means Telegram wants this account to make no more requests
// of this kind for Duration (FLOOD_WAIT_X, or FLOOD_PREMIUM_WAIT_X, which
// only non-Premium accounts get).
type FloodWaitError struct {
	Duration time.Duration
	Premium  bool
}

func (e *FloodWaitError) Error() string {
	kind := "FLOOD_WAIT"
	if e.Premium {
		kind = "FLOOD_PREMIUM_WAIT"
	}
	return fmt.Sprintf("telegram: %s_%d", kind, int64(e.Duration/time.Second))
}

// AsFloodWait returns the flood wait in err's chain, if any.
func AsFloodWait(err error) (*FloodWaitError, bool) {
	var f *FloodWaitError
	ok := errors.As(err, &f)
	return f, ok
}

// AuthLostError means the account's authorization is gone for good: the
// session was revoked or expired, or the account was banned or deleted. Its
// Worker must be logged in again, if that is still possible.
type AuthLostError struct {
	// Reason is Telegram's error type, such as SESSION_REVOKED,
	// AUTH_KEY_UNREGISTERED or USER_DEACTIVATED_BAN.
	Reason string
}

func (e *AuthLostError) Error() string {
	return "telegram: authorization lost: " + e.Description()
}

// Description says in words what happened.
func (e *AuthLostError) Description() string {
	what := map[string]string{
		"SESSION_REVOKED":       "session revoked",
		"SESSION_EXPIRED":       "session expired",
		"AUTH_KEY_UNREGISTERED": "session no longer known to Telegram (revoked, or the account was deleted or banned)",
		"AUTH_KEY_INVALID":      "session key invalid",
		"AUTH_KEY_DUPLICATED":   "session used by two connections at once",
		"USER_DEACTIVATED":      "account deleted",
		"USER_DEACTIVATED_BAN":  "account banned",
	}[e.Reason]
	if what == "" {
		return e.Reason
	}
	return what + " (" + e.Reason + ")"
}

// AsAuthLost returns the lost authorization in err's chain, if any.
func AsAuthLost(err error) (*AuthLostError, bool) {
	var a *AuthLostError
	ok := errors.As(err, &a)
	return a, ok
}

// ErrNotRegistered is returned by Client.Login for a phone number without a
// Telegram account. gramDAV never signs up new accounts.
var ErrNotRegistered = errors.New("this phone number has no Telegram account, and gramDAV does not sign up new ones; log in with an existing user account")

// ErrFileReferenceExpired means a Document's file reference is no longer
// valid. Fetch the message again (GetMessages) and retry with the new one.
var ErrFileReferenceExpired = errors.New("telegram: FILE_REFERENCE_EXPIRED")

// RPCError is any other error Telegram returned, such as CHANNEL_PRIVATE,
// LIMIT_INVALID or PHONE_CODE_INVALID.
type RPCError struct {
	Code int
	Type string
}

func (e *RPCError) Error() string { return fmt.Sprintf("telegram: %s (%d)", e.Type, e.Code) }

// IsRPC reports whether err's chain holds an RPCError of type typ.
func IsRPC(err error, typ string) bool {
	var r *RPCError
	return errors.As(err, &r) && r.Type == typ
}
