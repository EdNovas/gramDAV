package telegram_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"
	"time"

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

func upload(t *testing.T, w worker, ch telegram.Channel, data []byte) telegram.Message {
	t.Helper()
	msg, err := telegram.Upload(context.Background(), w, ch, bytes.NewReader(data), telegram.UploadOptions{Size: -1})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	return msg
}

func TestGetFileAcceptsOnlyAlignedRequestsWithinOneMiB(t *testing.T) {
	s := newStorage(t, fake.New())
	doc := *upload(t, s.alice, s.aliceCh, randomBytes(t, 3<<20)).Document
	const kib = 1 << 10
	for _, tc := range []struct {
		offset int64
		limit  int
		ok     bool
	}{
		{0, 1 << 20, true},
		{2 << 20, 1 << 20, true},
		{4 * kib, 4 * kib, true},
		{(1 << 20) - 512*kib, 512 * kib, true},
		{(1 << 20) + 256*kib, 256 * kib, true},
		{1000, 4 * kib, false},              // offset not a multiple of 4 KiB
		{0, 1000, false},                    // limit not a multiple of 4 KiB
		{0, 12 * kib, false},                // limit does not divide 1 MiB
		{0, 2 << 20, false},                 // limit over 1 MiB
		{(1 << 20) - 4*kib, 8 * kib, false}, // crosses a 1 MiB boundary
		{512 * kib, 1 << 20, false},         // crosses a 1 MiB boundary
	} {
		_, err := s.alice.GetFile(context.Background(), doc, tc.offset, tc.limit)
		if tc.ok && err != nil {
			t.Errorf("GetFile(offset %d, limit %d): %v", tc.offset, tc.limit, err)
		}
		if !tc.ok && !telegram.IsRPC(err, "LIMIT_INVALID") && !telegram.IsRPC(err, "OFFSET_INVALID") {
			t.Errorf("GetFile(offset %d, limit %d): err = %v, want LIMIT_INVALID or OFFSET_INVALID", tc.offset, tc.limit, err)
		}
	}
	// The end of the file comes back short, and past it, empty.
	if b, err := s.alice.GetFile(context.Background(), doc, 3<<20, 1<<20); err != nil || len(b) != 0 {
		t.Errorf("GetFile past the end = %d bytes, %v; want 0 bytes", len(b), err)
	}
}

func TestExpiredFileReferencesWorkAgainAfterFetchingTheMessage(t *testing.T) {
	ctx := context.Background()
	tg := fake.New()
	s := newStorage(t, tg)
	data := randomBytes(t, 5000)
	msg := upload(t, s.alice, s.aliceCh, data)

	tg.ExpireFileReferences()
	if _, err := s.alice.GetFile(ctx, *msg.Document, 0, 4096); !errors.Is(err, telegram.ErrFileReferenceExpired) {
		t.Fatalf("GetFile with an expired reference: err = %v, want ErrFileReferenceExpired", err)
	}
	msgs, err := s.alice.GetMessages(ctx, s.aliceCh, []int{msg.ID})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.alice.GetFile(ctx, *msgs[0].Document, 0, 8192)
	if err != nil || !bytes.Equal(b, data) {
		t.Errorf("GetFile with a fresh reference = %d bytes, %v; want the %d uploaded", len(b), err, len(data))
	}
}

func TestDeletedMessagesHaveNoDocument(t *testing.T) {
	ctx := context.Background()
	tg := fake.New()
	s := newStorage(t, tg)
	kept := upload(t, s.alice, s.aliceCh, randomBytes(t, 100))
	gone := upload(t, s.alice, s.aliceCh, randomBytes(t, 100))
	lost := upload(t, s.alice, s.aliceCh, randomBytes(t, 100))

	// bob, an admin, deletes alice's message; someone else deletes another.
	if err := s.bob.DeleteMessages(ctx, s.bobCh, []int{gone.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.bob.DeleteMessages(ctx, s.bobCh, []int{gone.ID}); err != nil {
		t.Errorf("deleting a deleted message again: %v", err)
	}
	tg.DeleteMessage(s.aliceCh.ID, lost.ID)

	msgs, err := s.alice.GetMessages(ctx, s.aliceCh, []int{lost.ID, kept.ID, 999, gone.ID})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{false, true, false, false} {
		if got := msgs[i].Document != nil; got != want || msgs[i].ID != []int{lost.ID, kept.ID, 999, gone.ID}[i] {
			t.Errorf("message %d: has document = %v, want %v", msgs[i].ID, got, want)
		}
	}
	if _, err := s.alice.GetFile(ctx, *gone.Document, 0, 4096); !errors.Is(err, telegram.ErrFileReferenceExpired) {
		t.Errorf("reading a deleted message's document: err = %v, want ErrFileReferenceExpired", err)
	}
	if _, err := s.alice.GetMessages(ctx, s.aliceCh, make([]int, telegram.MaxMessagesPerCall+1)); err == nil {
		t.Errorf("GetMessages with %d IDs succeeded", telegram.MaxMessagesPerCall+1)
	}
}

func TestACorruptedByteIsWhatReadersGetFromThenOn(t *testing.T) {
	tg := fake.New()
	s := newStorage(t, tg)
	data := randomBytes(t, 2<<20+5)
	msg := upload(t, s.alice, s.aliceCh, data)

	tg.CorruptByte(s.aliceCh.ID, msg.ID, 1<<20+3)

	want := bytes.Clone(data)
	want[1<<20+3] ^= 0xff
	if got := readAll(t, s.alice, *msg.Document); !bytes.Equal(got, want) {
		t.Error("after corrupting one byte, the document does not read as the original with that byte changed")
	}
	if got := tg.Messages(s.aliceCh.ID)[0].Data; !bytes.Equal(got, want) {
		t.Error("Messages does not show the corrupted byte")
	}
}

func TestUploadsStayWithinTheAccountsPartLimit(t *testing.T) {
	ctx := context.Background()
	tg := fake.New()
	tg.SetUploadMaxParts(2, 4)
	s := newStorage(t, tg)
	acct, err := s.alice.Self(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acct.UploadMaxParts != 2 {
		t.Fatalf("UploadMaxParts = %d, want 2", acct.UploadMaxParts)
	}

	_, err = telegram.Upload(ctx, s.alice, s.aliceCh, bytes.NewReader(randomBytes(t, 2*telegram.PartSize+1)),
		telegram.UploadOptions{Size: -1, MaxParts: acct.UploadMaxParts})
	if !errors.Is(err, telegram.ErrTooLarge) {
		t.Errorf("uploading 3 parts with a limit of 2: err = %v, want ErrTooLarge", err)
	}
	// Telegram refuses the extra part too.
	err = s.alice.SaveFilePart(ctx, telegram.FilePart{FileID: 1, Part: 2, TotalParts: -1, Big: true, Bytes: make([]byte, telegram.PartSize)})
	if !telegram.IsRPC(err, "FILE_PARTS_INVALID") {
		t.Errorf("saving part 3 of a free account limited to 2: err = %v, want FILE_PARTS_INVALID", err)
	}
	if len(tg.Messages(s.aliceCh.ID)) != 0 {
		t.Error("a refused upload left a message behind")
	}

	// Exactly the limit, ending on a part boundary, is fine; so is Premium's.
	upload(t, s.alice, s.aliceCh, randomBytes(t, 2*telegram.PartSize))
	tg.SetPremium(s.alice.phone, true)
	upload(t, s.alice, s.aliceCh, randomBytes(t, 4*telegram.PartSize))
}

func TestSmallKnownSizesUseSmallFileParts(t *testing.T) {
	ctx := context.Background()
	tg := fake.New()
	s := newStorage(t, tg)
	var big []bool
	data := randomBytes(t, 3*telegram.PartSize)
	recorder := &partRecorder{Client: s.alice, big: &big}
	msg, err := telegram.Upload(ctx, recorder, s.aliceCh, bytes.NewReader(data), telegram.UploadOptions{Size: int64(len(data)), Parallel: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range big {
		if b {
			t.Error("a 1.5 MiB file of known size was sent as big file parts")
		}
	}
	if got := readAll(t, s.alice, *msg.Document); !bytes.Equal(got, data) {
		t.Error("read back different bytes")
	}
}

// partRecorder records whether each part was sent as a big file part.
type partRecorder struct {
	telegram.Client
	big *[]bool
}

func (r *partRecorder) SaveFilePart(ctx context.Context, p telegram.FilePart) error {
	*r.big = append(*r.big, p.Big)
	return r.Client.SaveFilePart(ctx, p)
}

// floodOnce makes the next n calls of method by w fail with flood.
func floodOnce(tg *fake.Telegram, w worker, method string, n int32, flood *telegram.FloodWaitError) *atomic.Int32 {
	left := &atomic.Int32{}
	left.Store(n)
	tg.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Phone == w.phone && c.Method == method && left.Add(-1) >= 0 {
			return flood
		}
		return nil
	})
	return left
}

func TestFloodWaitsComeBackTypedAndUploadLeavesTheDecisionToTheCaller(t *testing.T) {
	ctx := context.Background()
	tg := fake.New()
	s := newStorage(t, tg)
	data := randomBytes(t, 3*telegram.PartSize)
	premiumWait := &telegram.FloodWaitError{Duration: 10 * time.Minute, Premium: true}
	left := floodOnce(tg, s.alice, fake.MethodSaveFilePart, 1, premiumWait)

	// Nobody decides: the flood wait comes back with its duration.
	_, err := telegram.Upload(ctx, s.alice, s.aliceCh, bytes.NewReader(data), telegram.UploadOptions{Size: -1})
	if f, ok := telegram.AsFloodWait(err); !ok || f.Duration != 10*time.Minute || !f.Premium {
		t.Fatalf("upload hitting FLOOD_PREMIUM_WAIT_600: err = %v, want that flood wait", err)
	}

	// The caller waits it out: the part is sent again and the upload completes.
	left.Store(1)
	var waited []time.Duration
	msg, err := telegram.Upload(ctx, s.alice, s.aliceCh, bytes.NewReader(data), telegram.UploadOptions{
		Size: -1, Parallel: 1,
		OnFloodWait: func(_ context.Context, f *telegram.FloodWaitError) error {
			waited = append(waited, f.Duration)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("upload waiting out the flood: %v", err)
	}
	if len(waited) != 1 || waited[0] != 10*time.Minute {
		t.Errorf("OnFloodWait saw %v, want one 10m wait", waited)
	}
	if got := readAll(t, s.alice, *msg.Document); !bytes.Equal(got, data) {
		t.Error("read back different bytes")
	}

	// The caller gives up (to switch Workers): no message is posted.
	left.Store(1)
	switchWorker := errors.New("switch Worker")
	_, err = telegram.Upload(ctx, s.alice, s.aliceCh, bytes.NewReader(data), telegram.UploadOptions{
		Size:        -1,
		OnFloodWait: func(context.Context, *telegram.FloodWaitError) error { return switchWorker },
	})
	if !errors.Is(err, switchWorker) {
		t.Errorf("upload whose caller gives up: err = %v, want the caller's error", err)
	}
	if n := len(tg.Messages(s.aliceCh.ID)); n != 1 {
		t.Errorf("channel has %d messages, want only the completed upload", n)
	}

	// Reads report flood waits the same way.
	floodOnce(tg, s.bob, fake.MethodGetFile, 1, &telegram.FloodWaitError{Duration: 3 * time.Second})
	msgs, err := s.bob.GetMessages(ctx, s.bobCh, []int{msg.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.bob.GetFile(ctx, *msgs[0].Document, 0, telegram.MaxGetFileLimit)
	if f, ok := telegram.AsFloodWait(err); !ok || f.Duration != 3*time.Second || f.Premium {
		t.Errorf("GetFile hitting FLOOD_WAIT_3: err = %v, want that flood wait", err)
	}
}
