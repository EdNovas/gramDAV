package telegram_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"testing"

	"gramdav/internal/telegram"
	"gramdav/internal/telegram/fake"
)

// session is an in-memory telegram.SessionStorage.
type session struct{ data []byte }

func (s *session) LoadSession(context.Context) ([]byte, error) {
	if len(s.data) == 0 {
		return nil, telegram.ErrNoSession
	}
	return s.data, nil
}

func (s *session) StoreSession(_ context.Context, data []byte) error {
	s.data = data
	return nil
}

type answers struct{ phone string }

func (a answers) Phone(context.Context) (string, error)    { return a.phone, nil }
func (a answers) Code(context.Context) (string, error)     { return fake.LoginCode, nil }
func (a answers) Password(context.Context) (string, error) { return "", nil }

// worker is a logged-in account of the fake.
type worker struct {
	telegram.Client
	phone  string
	userID int64
}

func newWorker(t *testing.T, tg *fake.Telegram, phone string) worker {
	t.Helper()
	ctx := context.Background()
	userID := tg.AddAccount(fake.Account{Phone: phone})
	c, err := tg.Connect(ctx, &session{}, telegram.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Login(ctx, answers{phone}); err != nil {
		t.Fatal(err)
	}
	return worker{Client: c, phone: phone, userID: userID}
}

// storage is a channel created by alice with bob as admin, as each sees it.
type storage struct {
	alice, bob     worker
	aliceCh, bobCh telegram.Channel
}

func newStorage(t *testing.T, tg *fake.Telegram) storage {
	t.Helper()
	ctx := context.Background()
	s := storage{alice: newWorker(t, tg, "+1001"), bob: newWorker(t, tg, "+1002")}
	var err error
	if s.aliceCh, err = s.alice.CreateChannel(ctx, "storage"); err != nil {
		t.Fatal(err)
	}
	link, err := s.alice.ExportInvite(ctx, s.aliceCh)
	if err != nil {
		t.Fatal(err)
	}
	if s.bobCh, err = s.bob.JoinChannel(ctx, link); err != nil {
		t.Fatal(err)
	}
	if err := s.alice.PromoteAdmin(ctx, s.aliceCh, s.bob.userID); err != nil {
		t.Fatal(err)
	}
	return s
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// readAll reads doc in aligned 1 MiB blocks.
func readAll(t *testing.T, c telegram.Client, doc telegram.Document) []byte {
	t.Helper()
	var out []byte
	for off := int64(0); off < doc.Size; off += telegram.MaxGetFileLimit {
		b, err := c.GetFile(context.Background(), doc, off, telegram.MaxGetFileLimit)
		if err != nil {
			t.Fatalf("GetFile at %d: %v", off, err)
		}
		out = append(out, b...)
	}
	return out
}

func TestADocumentUploadedByOneWorkerIsReadByAnotherWithItsOwnAccessHash(t *testing.T) {
	ctx := context.Background()
	s := newStorage(t, fake.New())
	data := randomBytes(t, 3*telegram.PartSize+12345)

	msg, err := telegram.Upload(ctx, s.alice, s.aliceCh, bytes.NewReader(data), telegram.UploadOptions{Size: -1})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if msg.Document == nil || msg.Document.Size != int64(len(data)) {
		t.Fatalf("uploaded message %+v, want a document of %d bytes", msg, len(data))
	}

	// bob must fetch the message with his own channel access hash...
	if _, err := s.bob.GetMessages(ctx, s.aliceCh, []int{msg.ID}); !telegram.IsRPC(err, "CHANNEL_INVALID") {
		t.Errorf("bob fetching with alice's channel access hash: err = %v, want CHANNEL_INVALID", err)
	}
	msgs, err := s.bob.GetMessages(ctx, s.bobCh, []int{msg.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Document == nil {
		t.Fatalf("bob got %+v, want the document", msgs)
	}
	// ...and read it with his own document access hash, not alice's.
	if _, err := s.bob.GetFile(ctx, *msg.Document, 0, telegram.MaxGetFileLimit); err == nil {
		t.Error("bob read alice's document location")
	}
	if got := readAll(t, s.bob, *msgs[0].Document); !bytes.Equal(got, data) {
		t.Errorf("bob read %d bytes that differ from the %d uploaded", len(got), len(data))
	}
}

var _ = errors.New
