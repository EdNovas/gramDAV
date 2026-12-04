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
func New(appID int, appHash string, log *slog.Logger) (*Network, error) {
	if appID == 0 || appHash == "" {
		return nil, errors.New("telegram.api_id and telegram.api_hash are required (create them at https://my.telegram.org)")
	}
	return &Network{appID: appID, appHash: appHash, log: log}, nil
}

// Connect implements telegram.Network.
func (n *Network) Connect(ctx context.Context, s telegram.SessionStorage, o telegram.ConnectOptions) (telegram.Client, error) {
	return nil, errors.New("gotd: not implemented yet")
}
