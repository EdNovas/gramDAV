// Package gotd implements telegram.Network over gotd/td, against real
// Telegram. It is a thin translation: every method is one Telegram request
// (PromoteAdmin and JoinChannel look a user or channel up first), gotd's
// helpers that sleep out flood waits (uploader, downloader) are not used, and
// gotd's errors become the interface's typed errors in convert.
//
// Only the error translation and the client configuration parsing are tested
// here; the rest needs real Telegram (ticket 13).
package gotd

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/gotd/td/session"
	tdtelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"gramdav/internal/telegram"
)

// Network is real Telegram.
type Network struct {
	appID   int
	appHash string
	log     *slog.Logger
}

// New returns real Telegram for the API credentials from my.telegram.org.
// Missing credentials are reported by Connect, so that gramDAV runs without
// them as long as it has no Workers.
func New(appID int, appHash string, log *slog.Logger) *Network {
	return &Network{appID: appID, appHash: appHash, log: log}
}

// Connect implements telegram.Network. It returns once the connection is
// ready for requests; ctx bounds only that.
func (n *Network) Connect(ctx context.Context, s telegram.SessionStorage, o telegram.ConnectOptions) (telegram.Client, error) {
	if n.appID == 0 || n.appHash == "" {
		return nil, errors.New("telegram.api_id and telegram.api_hash must be set in the config file (create them at https://my.telegram.org)")
	}
	c := &client{onAuthLost: o.OnAuthLost}
	c.tc = tdtelegram.NewClient(n.appID, n.appHash, tdtelegram.Options{
		SessionStorage: sessionStorage{s},
		NoUpdates:      true,
		// GetFile goes over FileDC's pool; 0 keeps gotd's default.
		FilePoolSize: int64(o.DownloadConnections),
		OnAuthLost: func(_ context.Context, err error) error {
			c.convert(err) // reports it
			return err     // stops the client
		},
	})
	if err := c.tc.Start(ctx); err != nil {
		return nil, c.convert(err)
	}
	c.api = c.tc.API()
	return c, nil
}

// sessionStorage adapts telegram.SessionStorage to gotd's.
type sessionStorage struct{ s telegram.SessionStorage }

func (a sessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	data, err := a.s.LoadSession(ctx)
	if errors.Is(err, telegram.ErrNoSession) {
		return nil, session.ErrNotFound
	}
	return data, err
}

func (a sessionStorage) StoreSession(ctx context.Context, data []byte) error {
	return a.s.StoreSession(ctx, data)
}

type client struct {
	tc         *tdtelegram.Client
	api        *tg.Client
	onAuthLost func(*telegram.AuthLostError)
	lostOnce   sync.Once
}

// convert turns gotd's errors into the interface's, and reports a lost
// authorization.
func (c *client) convert(err error) error {
	if err == nil {
		return nil
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		rpc, _ := tgerr.As(err)
		return &telegram.FloodWaitError{Duration: d, Premium: rpc != nil && rpc.Type == "FLOOD_PREMIUM_WAIT"}
	}
	var stopped *tdtelegram.AuthLostError
	if tdtelegram.IsAuthLost(err) || errors.As(err, &stopped) {
		reason := "AUTH_KEY_UNREGISTERED"
		if rpc, ok := tgerr.As(err); ok {
			reason = rpc.Type
		}
		lost := &telegram.AuthLostError{Reason: reason}
		if c.onAuthLost != nil {
			c.lostOnce.Do(func() { c.onAuthLost(lost) })
		}
		return lost
	}
	if errors.Is(err, auth.ErrPasswordInvalid) {
		return &telegram.RPCError{Code: 400, Type: "PASSWORD_HASH_INVALID"}
	}
	if rpc, ok := tgerr.As(err); ok {
		if strings.HasPrefix(rpc.Type, "FILE_REFERENCE_") {
			return fmt.Errorf("%w (%s)", telegram.ErrFileReferenceExpired, rpc.Type)
		}
		return &telegram.RPCError{Code: rpc.Code, Type: rpc.Type}
	}
	return err
}

func (c *client) Login(ctx context.Context, p telegram.Prompter) error {
	flow := auth.NewFlow(authenticator{p}, auth.SendCodeOptions{})
	return c.convert(c.tc.Auth().IfNecessary(ctx, flow))
}

// authenticator adapts telegram.Prompter to gotd's login flow and refuses to
// sign up new accounts (ADR-0001).
type authenticator struct{ p telegram.Prompter }

func (a authenticator) Phone(ctx context.Context) (string, error)    { return a.p.Phone(ctx) }
func (a authenticator) Password(ctx context.Context) (string, error) { return a.p.Password(ctx) }
func (a authenticator) Code(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
	return a.p.Code(ctx)
}
func (authenticator) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return telegram.ErrNotRegistered
}
func (authenticator) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, telegram.ErrNotRegistered
}

func (c *client) Self(ctx context.Context) (telegram.Account, error) {
	self, err := c.tc.Self(ctx)
	if err != nil {
		return telegram.Account{}, c.convert(err)
	}
	cfg, err := c.api.HelpGetAppConfig(ctx, 0)
	if err != nil {
		return telegram.Account{}, c.convert(err)
	}
	return telegram.Account{
		UserID:         self.ID,
		Bot:            self.Bot,
		DC:             c.tc.Config().ThisDC,
		Premium:        self.Premium,
		UploadMaxParts: uploadMaxParts(cfg, self.Premium),
	}, nil
}

// uploadMaxParts reads upload_max_fileparts_default or _premium from the
// client configuration; 0 if it is not there.
func uploadMaxParts(cfg tg.HelpAppConfigClass, premium bool) int {
	key := "upload_max_fileparts_default"
	if premium {
		key = "upload_max_fileparts_premium"
	}
	ac, ok := cfg.(*tg.HelpAppConfig)
	if !ok {
		return 0
	}
	obj, ok := ac.Config.(*tg.JSONObject)
	if !ok {
		return 0
	}
	for _, kv := range obj.Value {
		if n, ok := kv.Value.(*tg.JSONNumber); ok && kv.Key == key {
			return int(n.Value)
		}
	}
	return 0
}

func inputChannel(ch telegram.Channel) *tg.InputChannel {
	return &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
}

func channelIn(u tg.UpdatesClass) (telegram.Channel, error) {
	var chats []tg.ChatClass
	switch u := u.(type) {
	case *tg.Updates:
		chats = u.Chats
	case *tg.UpdatesCombined:
		chats = u.Chats
	}
	for _, chat := range chats {
		if ch, ok := chat.(*tg.Channel); ok {
			h, _ := ch.GetAccessHash()
			return telegram.Channel{ID: ch.ID, AccessHash: h}, nil
		}
	}
	return telegram.Channel{}, fmt.Errorf("telegram: no channel in response %T", u)
}

func (c *client) CreateChannel(ctx context.Context, title string) (telegram.Channel, error) {
	u, err := c.api.ChannelsCreateChannel(ctx, &tg.ChannelsCreateChannelRequest{Broadcast: true, Title: title})
	if err != nil {
		return telegram.Channel{}, c.convert(err)
	}
	return channelIn(u)
}

func (c *client) ExportInvite(ctx context.Context, ch telegram.Channel) (string, error) {
	inv, err := c.api.MessagesExportChatInvite(ctx, &tg.MessagesExportChatInviteRequest{
		Peer: &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
	})
	if err != nil {
		return "", c.convert(err)
	}
	e, ok := inv.(*tg.ChatInviteExported)
	if !ok {
		return "", fmt.Errorf("telegram: unexpected invite %T", inv)
	}
	return e.Link, nil
}

func (c *client) JoinChannel(ctx context.Context, invite string) (telegram.Channel, error) {
	hash := invite[strings.LastIndexAny(invite, "/+")+1:]
	res, err := c.api.MessagesImportChatInvite(ctx, hash)
	if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
		check, err := c.api.MessagesCheckChatInvite(ctx, hash)
		if err != nil {
			return telegram.Channel{}, c.convert(err)
		}
		if already, ok := check.(*tg.ChatInviteAlready); ok {
			if ch, ok := already.Chat.(*tg.Channel); ok {
				h, _ := ch.GetAccessHash()
				return telegram.Channel{ID: ch.ID, AccessHash: h}, nil
			}
		}
		return telegram.Channel{}, fmt.Errorf("telegram: unexpected invite check %T", check)
	}
	if err != nil {
		return telegram.Channel{}, c.convert(err)
	}
	ok, isOK := res.(*tg.MessagesChatInviteJoinResultOk)
	if !isOK {
		return telegram.Channel{}, fmt.Errorf("telegram: unexpected join result %T", res)
	}
	return channelIn(ok.Updates)
}

func (c *client) PromoteAdmin(ctx context.Context, ch telegram.Channel, userID int64) error {
	in := inputChannel(ch)
	const page = 200
	for offset := 0; ; offset += page {
		res, err := c.api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: in, Filter: &tg.ChannelParticipantsRecent{}, Offset: offset, Limit: page,
		})
		if err != nil {
			return c.convert(err)
		}
		ps, ok := res.(*tg.ChannelsChannelParticipants)
		if !ok {
			return fmt.Errorf("telegram: unexpected participants %T", res)
		}
		for _, p := range ps.Participants {
			switch p := p.(type) {
			case *tg.ChannelParticipantCreator:
				if p.UserID == userID {
					return nil
				}
			case *tg.ChannelParticipantAdmin:
				if p.UserID == userID {
					return nil
				}
			}
		}
		for _, u := range ps.Users {
			if u, ok := u.(*tg.User); ok && u.ID == userID {
				_, err := c.api.ChannelsEditAdmin(ctx, &tg.ChannelsEditAdminRequest{
					Channel: in,
					UserID:  &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash},
					AdminRights: tg.ChatAdminRights{
						PostMessages: true, EditMessages: true, DeleteMessages: true, InviteUsers: true,
					},
				})
				return c.convert(err)
			}
		}
		if len(ps.Participants) < page {
			return &telegram.RPCError{Code: 400, Type: "USER_NOT_PARTICIPANT"}
		}
	}
}

func (c *client) SaveFilePart(ctx context.Context, p telegram.FilePart) error {
	// Telegram answers false when it did not save the part; gotd retries
	// that, and so do we, a few times.
	for range 3 {
		var saved bool
		var err error
		if p.Big {
			saved, err = c.api.UploadSaveBigFilePart(ctx, &tg.UploadSaveBigFilePartRequest{
				FileID: p.FileID, FilePart: p.Part, FileTotalParts: p.TotalParts, Bytes: p.Bytes,
			})
		} else {
			saved, err = c.api.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{
				FileID: p.FileID, FilePart: p.Part, Bytes: p.Bytes,
			})
		}
		if err != nil {
			return c.convert(err)
		}
		if saved {
			return nil
		}
	}
	return fmt.Errorf("telegram: part %d was not saved", p.Part)
}

func (c *client) SendDocument(ctx context.Context, ch telegram.Channel, f telegram.UploadedFile) (telegram.Message, error) {
	var file tg.InputFileClass = &tg.InputFile{ID: f.ID, Parts: f.Parts, Name: f.Name}
	if f.Big {
		file = &tg.InputFileBig{ID: f.ID, Parts: f.Parts, Name: f.Name}
	}
	var rnd [8]byte
	rand.Read(rnd[:])
	u, err := c.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
		RandomID: int64(binary.LittleEndian.Uint64(rnd[:]) >> 1),
		Media: &tg.InputMediaUploadedDocument{
			ForceFile:  true,
			File:       file,
			MimeType:   "application/octet-stream",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: f.Name}},
		},
	})
	if err != nil {
		return telegram.Message{}, c.convert(err)
	}
	var updates []tg.UpdateClass
	switch u := u.(type) {
	case *tg.Updates:
		updates = u.Updates
	case *tg.UpdatesCombined:
		updates = u.Updates
	}
	for _, x := range updates {
		if m, ok := x.(*tg.UpdateNewChannelMessage); ok {
			return telegram.Message{ID: m.Message.GetID(), Document: documentIn(m.Message)}, nil
		}
	}
	return telegram.Message{}, fmt.Errorf("telegram: no message in response %T", u)
}

// documentIn returns the document a message holds, or nil.
func documentIn(m tg.MessageClass) *telegram.Document {
	msg, ok := m.(*tg.Message)
	if !ok {
		return nil
	}
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return nil
	}
	return &telegram.Document{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference, DC: doc.DCID, Size: doc.Size}
}

func (c *client) GetMessages(ctx context.Context, ch telegram.Channel, ids []int) ([]telegram.Message, error) {
	in := make([]tg.InputMessageClass, len(ids))
	for i, id := range ids {
		in[i] = &tg.InputMessageID{ID: id}
	}
	res, err := c.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: inputChannel(ch), ID: in})
	if err != nil {
		return nil, c.convert(err)
	}
	var msgs []tg.MessageClass
	switch r := res.(type) {
	case *tg.MessagesChannelMessages:
		msgs = r.Messages
	case *tg.MessagesMessages:
		msgs = r.Messages
	case *tg.MessagesMessagesSlice:
		msgs = r.Messages
	default:
		return nil, fmt.Errorf("telegram: unexpected messages %T", res)
	}
	byID := map[int]*telegram.Document{}
	for _, m := range msgs {
		byID[m.GetID()] = documentIn(m)
	}
	out := make([]telegram.Message, len(ids))
	for i, id := range ids {
		out[i] = telegram.Message{ID: id, Document: byID[id]}
	}
	return out, nil
}

func (c *client) GetFile(ctx context.Context, doc telegram.Document, offset int64, limit int) ([]byte, error) {
	inv, err := c.tc.FileDC(ctx, doc.DC)
	if err != nil {
		return nil, c.convert(err)
	}
	res, err := tg.NewClient(inv).UploadGetFile(ctx, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference},
		Offset:   offset,
		Limit:    limit,
	})
	if err != nil {
		return nil, c.convert(err)
	}
	f, ok := res.(*tg.UploadFile)
	if !ok {
		return nil, fmt.Errorf("telegram: unexpected file %T", res)
	}
	return f.Bytes, nil
}

func (c *client) DeleteMessages(ctx context.Context, ch telegram.Channel, ids []int) error {
	_, err := c.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{Channel: inputChannel(ch), ID: ids})
	return c.convert(err)
}

func (c *client) Close() error { return c.tc.Close() }
