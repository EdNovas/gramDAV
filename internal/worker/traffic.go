package worker

import (
	"context"
	"sync/atomic"

	"gramdav/internal/telegram"
)

// Traffic is what a Worker moved through Telegram since serve started, for
// metrics (upload and download speeds are its rates).
type Traffic struct {
	// Uploaded counts the bytes of the upload parts Telegram accepted.
	Uploaded int64
	// Downloaded counts the bytes Telegram returned to block requests
	// (GetFile), including those of requests sent again.
	Downloaded int64
}

// Traffic returns what each Worker connected since the Manager started
// moved, by Worker ID; it survives reconnecting.
func (m *Manager) Traffic() map[int64]Traffic {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := make(map[int64]Traffic, len(m.traffic))
	for id, c := range m.traffic {
		t[id] = Traffic{Uploaded: c.uploaded.Load(), Downloaded: c.downloaded.Load()}
	}
	return t
}

// trafficOf returns the counters of the Worker with ID id.
func (m *Manager) trafficOf(id int64) *trafficCounters {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.traffic[id]
	if c == nil {
		c = &trafficCounters{}
		m.traffic[id] = c
	}
	return c
}

type trafficCounters struct{ uploaded, downloaded atomic.Int64 }

// countingClient counts what a Worker's client uploads and downloads.
type countingClient struct {
	telegram.Client
	c *trafficCounters
}

func (c countingClient) SaveFilePart(ctx context.Context, p telegram.FilePart) error {
	err := c.Client.SaveFilePart(ctx, p)
	if err == nil {
		c.c.uploaded.Add(int64(len(p.Bytes)))
	}
	return err
}

func (c countingClient) GetFile(ctx context.Context, d telegram.Document, offset int64, limit int) ([]byte, error) {
	data, err := c.Client.GetFile(ctx, d, offset, limit)
	c.c.downloaded.Add(int64(len(data)))
	return data, err
}
