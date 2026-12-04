// Package gotd implements telegram.Network over gotd/td, against real
// Telegram.
package gotd

import (
	"context"
	"errors"
	"log/slog"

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

// Connect implements telegram.Network.
func (n *Network) Connect(ctx context.Context, s telegram.SessionStorage, o telegram.ConnectOptions) (telegram.Client, error) {
	if n.appID == 0 || n.appHash == "" {
		return nil, errors.New("telegram.api_id and telegram.api_hash must be set in the config file (create them at https://my.telegram.org)")
	}
	return nil, errors.New("gotd: not implemented yet")
}
