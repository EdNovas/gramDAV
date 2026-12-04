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
//   - GetFile checks offset and limit with telegram.CheckGetFile. A client
//     has telegram.ConnectOptions.DownloadConnections connections for it:
//     further requests wait for one, as with gotd's file pool.
//   - GetMessages and DeleteMessages take at most 100 IDs.
//   - A SendDocument whose context ends while it is in flight (after the
//     interceptors) still posts the message, as Telegram may have taken the
//     request; the caller gets the context's error and not the message.
//
// Tests inject faults with [Telegram.Intercept] (flood waits, latency, any
// error, on any method of any account), [Telegram.RevokeSessions] and
// [Telegram.Ban], and change the world with [Telegram.SetPremium],
// [Telegram.SetUploadMaxParts] and [Telegram.ExpireFileReferences], and
// damage stored content with [Telegram.DeleteMessage],
// [Telegram.CorruptByte] and [Telegram.TruncateDocument], or reads of it
// with [Telegram.ShortenReads]. [Telegram.Connections] tells how many
// clients use an account's sessions at once. To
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
	"maps"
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
	secret       [8]byte // makes access hashes unguessable
	channels     map[int64]*channel
	invites      map[string]*channel // by invite hash
	uploads      map[uploadKey]*upload
	documents    map[int64]*document
	refEpoch     int              // bumped by ExpireFileReferences
	shortReads   int              // GetFile calls ShortenReads still shortens
	clients      map[*client]bool // connected and not closed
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
		nextID:    1000,
		accounts:  map[string]*account{},
		sessions:  map[string]*account{},
		maxParts:  [2]int{DefaultMaxPartsFree, DefaultMaxPartsPremium},
		channels:  map[int64]*channel{},
		invites:   map[string]*channel{},
		uploads:   map[uploadKey]*upload{},
		documents: map[int64]*document{},
		clients:   map[*client]bool{},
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
	if o.DownloadConnections > 0 {
		c.downloads = make(chan struct{}, o.DownloadConnections)
	}
	if err == nil && len(data) > 0 {
		key, ok := bytes.CutPrefix(data, []byte(sessionPrefix))
		if !ok {
			return nil, fmt.Errorf("fake telegram: malformed session %q", data)
		}
		c.authKey = string(key)
	}
	t.mu.Lock()
	t.clients[c] = true
	t.mu.Unlock()
	return c, nil
}

// Connections returns how many clients that are connected, and not closed,
// use a session of the account with this phone number.
func (t *Telegram) Connections(phone string) int {
	t.mu.Lock()
	clients := slices.Collect(maps.Keys(t.clients))
	t.mu.Unlock()
	keys := make([]string, len(clients))
	for i, c := range clients {
		c.mu.Lock()
		keys[i] = c.authKey
		c.mu.Unlock()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, k := range keys {
		if acc := t.sessions[k]; acc != nil && acc.Phone == phone {
			n++
		}
	}
	return n
}

// SessionMarker starts every session the fake stores, so that tests can tell
// a plaintext session from an encrypted one.
const SessionMarker = "gramdav-fake-session:"

const sessionPrefix = SessionMarker

type client struct {
	t       *Telegram
	storage telegram.SessionStorage
	opts    telegram.ConnectOptions

	// downloads holds a token per GetFile in flight: one per download
	// connection. nil means as many as asked.
	downloads chan struct{}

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

// channel is a private broadcast channel.
type channel struct {
	id      int64
	title   string
	creator int64
	// members maps user IDs to whether they are admins. The creator is.
	members     map[int64]bool
	messages    map[int]*message
	lastMessage int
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
	ch := &channel{id: c.t.id(), title: title, creator: acc.userID,
		members: map[int64]bool{acc.userID: true}, messages: map[int]*message{}}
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

// upload is a file whose parts are being saved.
type upload struct {
	big   bool
	total int // TotalParts a part announced, or -1
	parts map[int][]byte
}

type uploadKey struct {
	user   int64
	fileID int64
}

// message is a channel message with a document.
type message struct {
	id      int
	doc     int64
	deleted bool
}

// document is an uploaded file.
type document struct {
	id      int64
	dc      int
	data    []byte
	deleted bool
}

func errParts() error { return &telegram.RPCError{Code: 400, Type: "FILE_PARTS_INVALID"} }

func (c *client) SaveFilePart(ctx context.Context, p telegram.FilePart) error {
	acc, err := c.begin(ctx, MethodSaveFilePart)
	if err != nil {
		return err
	}
	defer c.t.mu.Unlock()
	switch {
	case len(p.Bytes) == 0:
		return &telegram.RPCError{Code: 400, Type: "FILE_PART_EMPTY"}
	case len(p.Bytes) > telegram.PartSize:
		return &telegram.RPCError{Code: 400, Type: "FILE_PART_TOO_BIG"}
	case p.Part < 0 || p.Part >= c.t.maxPartsOf(acc):
		return errParts()
	case p.Big && (p.TotalParts == 0 || p.TotalParts < -1 || (p.TotalParts > 0 && p.Part >= p.TotalParts)):
		return errParts()
	}
	key := uploadKey{acc.userID, p.FileID}
	u := c.t.uploads[key]
	if u == nil {
		u = &upload{big: p.Big, total: -1, parts: map[int][]byte{}}
		c.t.uploads[key] = u
	}
	if u.big != p.Big {
		return errParts()
	}
	if p.Big && p.TotalParts > 0 {
		if u.total > 0 && u.total != p.TotalParts {
			return errParts()
		}
		u.total = p.TotalParts
	}
	u.parts[p.Part] = bytes.Clone(p.Bytes)
	return nil
}

func (t *Telegram) maxPartsOf(acc *account) int {
	if acc.Premium {
		return t.maxParts[1]
	}
	return t.maxParts[0]
}

func (c *client) SendDocument(ctx context.Context, ch telegram.Channel, f telegram.UploadedFile) (telegram.Message, error) {
	acc, err := c.begin(ctx, MethodSendDocument)
	if err != nil {
		return telegram.Message{}, err
	}
	defer c.t.mu.Unlock()
	x, err := c.t.channel(acc, ch)
	if err != nil {
		return telegram.Message{}, err
	}
	if !x.members[acc.userID] {
		return telegram.Message{}, &telegram.RPCError{Code: 403, Type: "CHAT_WRITE_FORBIDDEN"}
	}
	key := uploadKey{acc.userID, f.ID}
	u := c.t.uploads[key]
	if u == nil || u.big != f.Big || f.Parts <= 0 || f.Parts != len(u.parts) || f.Parts > c.t.maxPartsOf(acc) ||
		(u.total > 0 && u.total != f.Parts) {
		return telegram.Message{}, errParts()
	}
	var data []byte
	for i := range f.Parts {
		p, ok := u.parts[i]
		// Every part but the last is PartSize long.
		if !ok || (i < f.Parts-1 && len(p) != telegram.PartSize) {
			return telegram.Message{}, errParts()
		}
		data = append(data, p...)
	}
	if !f.Big && len(data) > telegram.SmallFileLimit {
		return telegram.Message{}, &telegram.RPCError{Code: 400, Type: "FILE_PARTS_INVALID"}
	}
	delete(c.t.uploads, key)
	doc := &document{id: c.t.id(), dc: acc.DC, data: data}
	c.t.documents[doc.id] = doc
	x.lastMessage++
	m := &message{id: x.lastMessage, doc: doc.id}
	x.messages[m.id] = m
	if err := ctx.Err(); err != nil {
		return telegram.Message{}, err
	}
	return telegram.Message{ID: m.id, Document: c.t.documentFor(acc, doc)}, nil
}

// documentFor returns doc as acc sees it. t.mu must be held.
func (t *Telegram) documentFor(acc *account, doc *document) *telegram.Document {
	return &telegram.Document{
		ID:            doc.id,
		AccessHash:    t.accessHash('d', doc.id, acc.userID),
		FileReference: t.fileReference(acc, doc),
		DC:            doc.dc,
		Size:          int64(len(doc.data)),
	}
}

// fileReference is acc's current file reference for doc. It changes when
// ExpireFileReferences is called.
func (t *Telegram) fileReference(acc *account, doc *document) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(t.accessHash('r', doc.id^int64(t.refEpoch)<<32, acc.userID)))
	return b
}

// ExpireFileReferences makes every file reference handed out so far expire,
// as Telegram's do after some hours. GetFile then fails with
// telegram.ErrFileReferenceExpired until the message is fetched again.
func (t *Telegram) ExpireFileReferences() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refEpoch++
}

func checkIDs(ids []int) error {
	switch {
	case len(ids) == 0:
		return &telegram.RPCError{Code: 400, Type: "MESSAGE_IDS_EMPTY"}
	case len(ids) > telegram.MaxMessagesPerCall:
		// Telegram's limit; the fake refuses more so that callers batch.
		return &telegram.RPCError{Code: 400, Type: "LIMIT_INVALID"}
	}
	return nil
}

func (c *client) GetMessages(ctx context.Context, ch telegram.Channel, ids []int) ([]telegram.Message, error) {
	acc, err := c.begin(ctx, MethodGetMessages)
	if err != nil {
		return nil, err
	}
	defer c.t.mu.Unlock()
	x, err := c.t.channel(acc, ch)
	if err != nil {
		return nil, err
	}
	if err := checkIDs(ids); err != nil {
		return nil, err
	}
	out := make([]telegram.Message, len(ids))
	for i, id := range ids {
		out[i].ID = id
		if m := x.messages[id]; m != nil && !m.deleted {
			out[i].Document = c.t.documentFor(acc, c.t.documents[m.doc])
		}
	}
	return out, nil
}

func (c *client) GetFile(ctx context.Context, loc telegram.Document, offset int64, limit int) ([]byte, error) {
	// Like gotd's file pool: a request waits for a free connection and
	// holds it until answered.
	if c.downloads != nil {
		select {
		case c.downloads <- struct{}{}:
			defer func() { <-c.downloads }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	acc, err := c.begin(ctx, MethodGetFile)
	if err != nil {
		return nil, err
	}
	defer c.t.mu.Unlock()
	if err := telegram.CheckGetFile(offset, limit); err != nil {
		return nil, err
	}
	doc := c.t.documents[loc.ID]
	if doc == nil || loc.AccessHash != c.t.accessHash('d', loc.ID, acc.userID) {
		return nil, &telegram.RPCError{Code: 400, Type: "LOCATION_INVALID"}
	}
	// The document of a deleted message cannot be referenced any more;
	// fetching the message again shows that it is gone.
	if doc.deleted || !bytes.Equal(loc.FileReference, c.t.fileReference(acc, doc)) {
		return nil, telegram.ErrFileReferenceExpired
	}
	if offset >= int64(len(doc.data)) {
		return []byte{}, nil
	}
	data := doc.data[offset:min(offset+int64(limit), int64(len(doc.data)))]
	if c.t.shortReads > 0 && len(data) > 1 {
		c.t.shortReads--
		data = data[:len(data)/2]
	}
	return bytes.Clone(data), nil
}

func (c *client) DeleteMessages(ctx context.Context, ch telegram.Channel, ids []int) error {
	acc, err := c.begin(ctx, MethodDeleteMessages)
	if err != nil {
		return err
	}
	defer c.t.mu.Unlock()
	x, err := c.t.channel(acc, ch)
	if err != nil {
		return err
	}
	if !x.members[acc.userID] {
		return &telegram.RPCError{Code: 403, Type: "MESSAGE_DELETE_FORBIDDEN"}
	}
	if err := checkIDs(ids); err != nil {
		return err
	}
	for _, id := range ids {
		x.deleteMessage(c.t, id)
	}
	return nil
}

// deleteMessage deletes message id, if it exists, and its document.
func (x *channel) deleteMessage(t *Telegram, id int) {
	if m := x.messages[id]; m != nil && !m.deleted {
		m.deleted = true
		t.documents[m.doc].deleted = true
	}
}

// MessageInfo is a message's state, for tests to inspect.
type MessageInfo struct {
	ID int
	// Data is a copy of the message's document content.
	Data []byte
}

// Messages returns the messages of a channel that have not been deleted,
// in ID order.
func (t *Telegram) Messages(channelID int64) []MessageInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	x := t.channels[channelID]
	if x == nil {
		panic(fmt.Sprintf("fake telegram: no channel %d", channelID))
	}
	var out []MessageInfo
	for _, m := range x.messages {
		if !m.deleted {
			out = append(out, MessageInfo{ID: m.id, Data: bytes.Clone(t.documents[m.doc].data)})
		}
	}
	slices.SortFunc(out, func(a, b MessageInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// DeleteMessage deletes a message as if someone had deleted it in an
// official app, for tests of lost slices.
func (t *Telegram) DeleteMessage(channelID int64, id int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x := t.channels[channelID]; x != nil {
		x.deleteMessage(t, id)
	}
}

// CorruptByte inverts the byte at offset of the document of a message, as
// damage on Telegram's side would, for tests of corrupted content. Every
// later read of the document sees the changed byte.
func (t *Telegram) CorruptByte(channelID int64, id int, offset int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x := t.channels[channelID]
	if x == nil || x.messages[id] == nil {
		panic(fmt.Sprintf("fake telegram: no message %d in channel %d", id, channelID))
	}
	t.documents[x.messages[id].doc].data[offset] ^= 0xff
}

// TruncateDocument cuts the document of a message to its first size bytes,
// as damage on Telegram's side would: fetching the message reports the new
// size, and reads get only those bytes.
func (t *Telegram) TruncateDocument(channelID int64, id int, size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x := t.channels[channelID]
	if x == nil || x.messages[id] == nil {
		panic(fmt.Sprintf("fake telegram: no message %d in channel %d", id, channelID))
	}
	doc := t.documents[x.messages[id].doc]
	doc.data = doc.data[:size]
}

// ShortenReads makes the next n GetFile calls that return more than a byte
// return only the first half of it, as a glitch on Telegram's side might;
// the documents stay as they are. n replaces what is left of an earlier
// call's.
func (t *Telegram) ShortenReads(n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.shortReads = n
}

func (c *client) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.t.mu.Lock()
	delete(c.t.clients, c)
	c.t.mu.Unlock()
	return nil
}

func randomHex() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
