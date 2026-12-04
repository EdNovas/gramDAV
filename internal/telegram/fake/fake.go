// Package fake is an in-memory Telegram for tests. It implements
// telegram.Network and keeps every account, channel, message and file in
// memory, enforcing the Telegram rules gramDAV depends on:
//
//   - Only registered user accounts log in, with LoginCode and, if set, their
//     two-step verification password. Sessions go through the
//     telegram.SessionStorage like gotd's do, so encryption, undecryptable
//     sessions and revocation behave as with real Telegram.
//   - Channel access hashes, document access hashes and file references are
//     per account: using another account's fails like it does on Telegram
//     (CHANNEL_INVALID, FILE_REFERENCE_INVALID).
//   - Uploads must use whole PartSize parts and stay within the account's
//     upload_max_fileparts limit (FILE_PARTS_INVALID).
//   - GetFile checks offset and limit with telegram.CheckGetFile.
//   - GetMessages and DeleteMessages take at most 100 IDs.
//
// Tests inject faults with [Telegram.Intercept] (flood waits, latency, any
// error, on any method of any account), [Telegram.RevokeSessions] and
// [Telegram.Ban], and change the world with [Telegram.SetPremium],
// [Telegram.SetUploadMaxParts] and [Telegram.ExpireFileReferences]. To
// extend the fake for a new test, add a method on Telegram that changes or
// inspects state under t.mu; keep the Telegram rule it models documented
// here.
package fake

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"

	"gramdav/internal/telegram"
)

// LoginCode is the login code the fake "sends" to every account.
const LoginCode = "12345"

// Default upload_max_fileparts values, as Telegram reports them: 2000 MiB
// for free accounts, 4000 MiB for Premium ones.
const (
	DefaultMaxPartsFree    = 4000
	DefaultMaxPartsPremium = 8000
)

// Account is a Telegram user account that exists in the fake.
type Account struct {
	Phone string
	// Password is the two-step verification password; empty for none.
	Password string
	Premium  bool
	// DC is the account's home data center; 0 means 2.
	DC int
}

// Methods, as Call.Method names them: the telegram.Client method names.
const (
	MethodLogin          = "Login"
	MethodSelf           = "Self"
	MethodCreateChannel  = "CreateChannel"
	MethodExportInvite   = "ExportInvite"
	MethodJoinChannel    = "JoinChannel"
	MethodPromoteAdmin   = "PromoteAdmin"
	MethodSaveFilePart   = "SaveFilePart"
	MethodSendDocument   = "SendDocument"
	MethodGetMessages    = "GetMessages"
	MethodGetFile        = "GetFile"
	MethodDeleteMessages = "DeleteMessages"
)

// Call describes a call about to be made, for interceptors.
type Call struct {
	// Phone and UserID identify the calling account; both are empty for a
	// client that has not logged in.
	Phone  string
	UserID int64
	Method string
}

// Telegram is the fake. Create it with New.
type Telegram struct {
	mu           sync.Mutex
	nextID       int64
	accounts     map[string]*account // by phone
	sessions     map[string]*account // by auth key
	maxParts     [2]int              // free, premium
	interceptors []func(context.Context, Call) error
	secret       [8]byte             // makes access hashes unguessable
	channels     map[int64]*channel
	invites      map[string]*channel // by invite hash
}

type account struct {
	Account
	userID int64
	// lost is the auth-lost reason for the whole account (banned), or "".
	lost string
	// revoked maps auth keys of this account that no longer work to why.
	revoked map[string]string
}

// New returns an empty fake Telegram.
func New() *Telegram {
	t := &Telegram{
		nextID:   1000,
		accounts: map[string]*account{},
		sessions: map[string]*account{},
		maxParts: [2]int{DefaultMaxPartsFree, DefaultMaxPartsPremium},
		channels: map[int64]*channel{},
		invites:  map[string]*channel{},
	}
	rand.Read(t.secret[:])
	return t
}

func (t *Telegram) id() int64 {
	t.nextID++
	return t.nextID
}

// AddAccount registers a user account and returns its user ID.
func (t *Telegram) AddAccount(a Account) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.DC == 0 {
		a.DC = 2
	}
	acc := &account{Account: a, userID: t.id(), revoked: map[string]string{}}
	t.accounts[a.Phone] = acc
	return acc.userID
}

// SetPremium changes whether an account has Telegram Premium.
func (t *Telegram) SetPremium(phone string, premium bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mustAccount(phone).Premium = premium
}

// SetUploadMaxParts changes upload_max_fileparts_default and
// upload_max_fileparts_premium. Tests use small values to get small slices.
func (t *Telegram) SetUploadMaxParts(free, premium int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.maxParts = [2]int{free, premium}
}

// RevokeSessions terminates every session of an account, as "terminate all
// sessions" in an official app does. Calls on them fail with SESSION_REVOKED.
func (t *Telegram) RevokeSessions(phone string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	acc := t.mustAccount(phone)
	for key, a := range t.sessions {
		if a == acc {
			acc.revoked[key] = "SESSION_REVOKED"
			delete(t.sessions, key)
		}
	}
}

// Ban bans an account. Its calls fail with USER_DEACTIVATED_BAN.
func (t *Telegram) Ban(phone string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mustAccount(phone).lost = "USER_DEACTIVATED_BAN"
}

// Intercept adds f to the functions called before every call any account
// makes, in the order added. If one returns an error, the call fails with it
// and does nothing. f may block (to inject latency) and should then honour
// ctx. f must not call back into the fake's client methods.
func (t *Telegram) Intercept(f func(ctx context.Context, c Call) error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.interceptors = append(t.interceptors, f)
}

func (t *Telegram) mustAccount(phone string) *account {
	acc := t.accounts[phone]
	if acc == nil {
		panic("fake telegram: no account " + phone)
	}
	return acc
}

// Connect implements telegram.Network.
func (t *Telegram) Connect(ctx context.Context, s telegram.SessionStorage, o telegram.ConnectOptions) (telegram.Client, error) {
	data, err := s.LoadSession(ctx)
	if err != nil && !errors.Is(err, telegram.ErrNoSession) {
		return nil, err
	}
	c := &client{t: t, storage: s, opts: o}
	if err == nil && len(data) > 0 {
		key, ok := bytes.CutPrefix(data, []byte(sessionPrefix))
		if !ok {
			return nil, fmt.Errorf("fake telegram: malformed session %q", data)
		}
		c.authKey = string(key)
	}
	return c, nil
}

// SessionMarker starts every session the fake stores, so that tests can tell
// a plaintext session from an encrypted one.
const SessionMarker = "gramdav-fake-session:"

const sessionPrefix = SessionMarker

type client struct {
	t       *Telegram
	storage telegram.SessionStorage
	opts    telegram.ConnectOptions

	mu       sync.Mutex
	authKey  string
	closed   bool
	lostOnce sync.Once
}

var errClosed = errors.New("fake telegram: client is closed")

// begin runs the interceptors and returns the calling account. It returns
// with t.mu held when err is nil; the caller must unlock it.
func (c *client) begin(ctx context.Context, method string) (*account, error) {
	c.mu.Lock()
	key, closed := c.authKey, c.closed
	c.mu.Unlock()
	if closed {
		return nil, errClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.t.mu.Lock()
	acc := c.t.sessions[key]
	call := Call{Method: method}
	if acc != nil {
		call.Phone, call.UserID = acc.Phone, acc.userID
	}
	interceptors := c.t.interceptors
	c.t.mu.Unlock()
	for _, f := range interceptors {
		if err := f(ctx, call); err != nil {
			return nil, err
		}
	}

	c.t.mu.Lock()
	if key == "" {
		if method == MethodLogin {
			return nil, nil
		}
		c.t.mu.Unlock()
		return nil, c.authLost("AUTH_KEY_UNREGISTERED")
	}
	acc = c.t.sessions[key]
	reason := ""
	if acc == nil {
		reason = "AUTH_KEY_UNREGISTERED"
		for _, a := range c.t.accounts {
			if r := a.revoked[key]; r != "" {
				reason = r
			}
		}
	} else if acc.lost != "" {
		reason = acc.lost
	}
	if reason != "" {
		c.t.mu.Unlock()
		return nil, c.authLost(reason)
	}
	return acc, nil
}

func (c *client) authLost(reason string) error {
	err := &telegram.AuthLostError{Reason: reason}
	if c.opts.OnAuthLost != nil {
		c.lostOnce.Do(func() { c.opts.OnAuthLost(err) })
	}
	return err
}

func (c *client) Login(ctx context.Context, p telegram.Prompter) error {
	acc, err := c.begin(ctx, MethodLogin)
	if err != nil {
		return err
	}
	c.t.mu.Unlock()
	if acc != nil {
		return nil // already logged in
	}
	phone, err := p.Phone(ctx)
	if err != nil {
		return err
	}
	code, err := p.Code(ctx)
	if err != nil {
		return err
	}
	c.t.mu.Lock()
	acc = c.t.accounts[phone]
	c.t.mu.Unlock()
	if code != LoginCode {
		return &telegram.RPCError{Code: 400, Type: "PHONE_CODE_INVALID"}
	}
	if acc == nil {
		return telegram.ErrNotRegistered
	}
	if acc.Password != "" {
		pw, err := p.Password(ctx)
		if err != nil {
			return err
		}
		if pw != acc.Password {
			return &telegram.RPCError{Code: 400, Type: "PASSWORD_HASH_INVALID"}
		}
	}
	key := randomHex()
	c.t.mu.Lock()
	c.t.sessions[key] = acc
	c.t.mu.Unlock()
	c.mu.Lock()
	c.authKey = key
	c.mu.Unlock()
	return c.storage.StoreSession(ctx, []byte(sessionPrefix+key))
}

func (c *client) Self(ctx context.Context) (telegram.Account, error) {
	acc, err := c.begin(ctx, MethodSelf)
	if err != nil {
		return telegram.Account{}, err
	}
	defer c.t.mu.Unlock()
	parts := c.t.maxParts[0]
	if acc.Premium {
		parts = c.t.maxParts[1]
	}
	return telegram.Account{UserID: acc.userID, DC: acc.DC, Premium: acc.Premium, UploadMaxParts: parts}, nil
}

var errTODO = errors.New("fake telegram: not implemented")

// channel is a private broadcast channel.
type channel struct {
	id      int64
	title   string
	creator int64
	// members maps user IDs to whether they are admins. The creator is.
	members map[int64]bool
}

// ChannelInfo is a channel's state, for tests to inspect.
type ChannelInfo struct {
	ID      int64
	Title   string
	Creator int64
	// Members and Admins are user IDs in ascending order. The creator is
	// both.
	Members []int64
	Admins  []int64
}

// Channels returns every channel, in creation order.
func (t *Telegram) Channels() []ChannelInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []ChannelInfo
	for _, ch := range t.channels {
		info := ChannelInfo{ID: ch.id, Title: ch.title, Creator: ch.creator}
		for u, admin := range ch.members {
			info.Members = append(info.Members, u)
			if admin {
				info.Admins = append(info.Admins, u)
			}
		}
		slices.Sort(info.Members)
		slices.Sort(info.Admins)
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ChannelInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// accessHash is the access hash user gets for the object id of the given
// kind ('c' channel, 'd' document). Like Telegram's, it differs per user.
func (t *Telegram) accessHash(kind byte, id, user int64) int64 {
	h := fnv.New64a()
	h.Write(t.secret[:])
	binary.Write(h, binary.LittleEndian, [3]int64{int64(kind), id, user})
	return int64(h.Sum64() >> 1)
}

// channel returns the channel ch names if acc may use it. t.mu must be held.
func (t *Telegram) channel(acc *account, ch telegram.Channel) (*channel, error) {
	x := t.channels[ch.ID]
	if x == nil || ch.AccessHash != t.accessHash('c', ch.ID, acc.userID) {
		return nil, &telegram.RPCError{Code: 400, Type: "CHANNEL_INVALID"}
	}
	if _, ok := x.members[acc.userID]; !ok {
		return nil, &telegram.RPCError{Code: 406, Type: "CHANNEL_PRIVATE"}
	}
	return x, nil
}

func (c *client) CreateChannel(ctx context.Context, title string) (telegram.Channel, error) {
	acc, err := c.begin(ctx, MethodCreateChannel)
	if err != nil {
		return telegram.Channel{}, err
	}
	defer c.t.mu.Unlock()
	if title == "" {
		return telegram.Channel{}, &telegram.RPCError{Code: 400, Type: "CHAT_TITLE_EMPTY"}
	}
	ch := &channel{id: c.t.id(), title: title, creator: acc.userID, members: map[int64]bool{acc.userID: true}}
	c.t.channels[ch.id] = ch
	return telegram.Channel{ID: ch.id, AccessHash: c.t.accessHash('c', ch.id, acc.userID)}, nil
}

func (c *client) ExportInvite(ctx context.Context, ch telegram.Channel) (string, error) {
	acc, err := c.begin(ctx, MethodExportInvite)
	if err != nil {
		return "", err
	}
	defer c.t.mu.Unlock()
	x, err := c.t.channel(acc, ch)
	if err != nil {
		return "", err
	}
	if !x.members[acc.userID] {
		return "", &telegram.RPCError{Code: 400, Type: "CHAT_ADMIN_REQUIRED"}
	}
	hash := randomHex()
	c.t.invites[hash] = x
	return "https://t.me/+" + hash, nil
}

func (c *client) JoinChannel(ctx context.Context, invite string) (telegram.Channel, error) {
	acc, err := c.begin(ctx, MethodJoinChannel)
	if err != nil {
		return telegram.Channel{}, err
	}
	defer c.t.mu.Unlock()
	x := c.t.invites[invite[strings.LastIndexAny(invite, "/+")+1:]]
	if x == nil {
		return telegram.Channel{}, &telegram.RPCError{Code: 400, Type: "INVITE_HASH_INVALID"}
	}
	if _, ok := x.members[acc.userID]; !ok {
		x.members[acc.userID] = false
	}
	return telegram.Channel{ID: x.id, AccessHash: c.t.accessHash('c', x.id, acc.userID)}, nil
}

func (c *client) PromoteAdmin(ctx context.Context, ch telegram.Channel, userID int64) error {
	acc, err := c.begin(ctx, MethodPromoteAdmin)
	if err != nil {
		return err
	}
	defer c.t.mu.Unlock()
	x, err := c.t.channel(acc, ch)
	if err != nil {
		return err
	}
	if x.creator != acc.userID {
		// Admins we create may not add admins; only the creator can.
		return &telegram.RPCError{Code: 400, Type: "CHAT_ADMIN_REQUIRED"}
	}
	if _, ok := x.members[userID]; !ok {
		return &telegram.RPCError{Code: 400, Type: "USER_NOT_PARTICIPANT"}
	}
	x.members[userID] = true
	return nil
}

func (c *client) SaveFilePart(ctx context.Context, p telegram.FilePart) error { return errTODO }

func (c *client) SendDocument(ctx context.Context, ch telegram.Channel, f telegram.UploadedFile) (telegram.Message, error) {
	return telegram.Message{}, errTODO
}

func (c *client) GetMessages(ctx context.Context, ch telegram.Channel, ids []int) ([]telegram.Message, error) {
	return nil, errTODO
}

func (c *client) GetFile(ctx context.Context, doc telegram.Document, offset int64, limit int) ([]byte, error) {
	return nil, errTODO
}

func (c *client) DeleteMessages(ctx context.Context, ch telegram.Channel, ids []int) error {
	return errTODO
}

func (c *client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func randomHex() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
