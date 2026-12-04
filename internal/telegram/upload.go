package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"sync"
)

// UploadOptions tune Upload.
type UploadOptions struct {
	// Size is the stream's length if known, else -1. A known size up to
	// SmallFileLimit is sent as small file parts, anything else as big file
	// parts.
	Size int64
	// MaxParts is the most parts the account may upload
	// (Account.UploadMaxParts). A longer stream fails with ErrTooLarge
	// before its first extra part is sent. 0 means no limit here.
	MaxParts int
	// Parallel is how many parts are sent at once; default 4.
	Parallel int
	// OnFloodWait decides what a flood wait means. It is called when sending
	// a part or the message hits one; if it returns nil, that request is
	// sent again, otherwise Upload stops and returns its error. With
	// Parallel > 1 it may be called several times for one flood wait. If
	// OnFloodWait is nil, Upload returns the *FloodWaitError.
	OnFloodWait func(ctx context.Context, f *FloodWaitError) error
}

var (
	// ErrTooLarge means the stream has more than UploadOptions.MaxParts parts.
	ErrTooLarge = errors.New("telegram: file is larger than the account may upload")
	// ErrEmpty means the stream was empty; Telegram does not take empty
	// files.
	ErrEmpty = errors.New("telegram: cannot upload an empty file")
)

// Upload sends r to ch as a document message under a random file name and
// returns the message. It reads r one part ahead of what it sends, so the
// last part always carries the real number of parts. Nothing is sent to the
// channel unless every part was saved; parts saved before a failure expire
// on Telegram's side.
func Upload(ctx context.Context, c Client, ch Channel, r io.Reader, o UploadOptions) (Message, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	big := o.Size <= 0 || o.Size > SmallFileLimit
	fileID, name := randomID()
	parallel := o.Parallel
	if parallel <= 0 {
		parallel = 4
	}

	var (
		mu       sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		cancel()
	}
	parts := make(chan FilePart)
	var wg sync.WaitGroup
	for range parallel {
		wg.Go(func() {
			for p := range parts {
				if err := retryFlood(ctx, o, func() error { return c.SaveFilePart(ctx, p) }); err != nil {
					fail(err)
					return
				}
			}
		})
	}

	n, err := readParts(ctx, r, big, fileID, o.MaxParts, parts)
	close(parts)
	wg.Wait()
	if err != nil {
		fail(err)
	}
	if firstErr != nil {
		return Message{}, firstErr
	}
	var msg Message
	err = retryFlood(ctx, o, func() error {
		var err error
		msg, err = c.SendDocument(ctx, ch, UploadedFile{ID: fileID, Parts: n, Big: big, Name: name})
		return err
	})
	return msg, err
}

// readParts reads r in PartSize parts and hands them to parts, holding one
// part back until it knows whether it is the last. It returns the number of
// parts.
func readParts(ctx context.Context, r io.Reader, big bool, fileID int64, maxParts int, parts chan<- FilePart) (int, error) {
	var pending []byte
	n := 0
	for {
		buf := make([]byte, PartSize)
		got, err := io.ReadFull(r, buf)
		eof := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !eof {
			return n, err
		}
		if pending != nil {
			if maxParts > 0 && n >= maxParts {
				return n, ErrTooLarge
			}
			p := FilePart{FileID: fileID, Part: n, TotalParts: -1, Big: big, Bytes: pending}
			if got == 0 {
				p.TotalParts = n + 1
			}
			select {
			case parts <- p:
				n++
			case <-ctx.Done():
				return n, ctx.Err()
			}
		}
		if got == 0 {
			if n == 0 {
				return 0, ErrEmpty
			}
			return n, nil
		}
		pending = buf[:got]
		if got < PartSize {
			// A short read is the end: send it next round as the last part.
			r = eofReader{}
		}
	}
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

func retryFlood(ctx context.Context, o UploadOptions, call func() error) error {
	for {
		err := call()
		f, ok := AsFloodWait(err)
		if !ok || o.OnFloodWait == nil {
			return err
		}
		if err := o.OnFloodWait(ctx, f); err != nil {
			return err
		}
	}
}

// randomID returns a random file ID and a random file name, so that
// messages say nothing about their content (ADR-0003).
func randomID() (int64, string) {
	b := make([]byte, 24)
	rand.Read(b)
	return int64(binary.LittleEndian.Uint64(b) >> 1), hex.EncodeToString(b[8:])
}
