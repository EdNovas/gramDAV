package gotd

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"gramdav/internal/telegram"
)

func TestTelegramErrorsBecomeTheInterfacesTypedErrors(t *testing.T) {
	flood := func(d time.Duration, premium bool) func(error) bool {
		return func(err error) bool {
			f, ok := telegram.AsFloodWait(err)
			return ok && f.Duration == d && f.Premium == premium
		}
	}
	lost := func(reason string) func(error) bool {
		return func(err error) bool {
			a, ok := telegram.AsAuthLost(err)
			return ok && a.Reason == reason
		}
	}
	for _, tc := range []struct {
		in   error
		want func(error) bool
	}{
		{tgerr.New(420, "FLOOD_WAIT_30"), flood(30*time.Second, false)},
		{fmt.Errorf("send part: %w", tgerr.New(420, "FLOOD_PREMIUM_WAIT_7")), flood(7*time.Second, true)},
		{tgerr.New(401, "SESSION_REVOKED"), lost("SESSION_REVOKED")},
		{tgerr.New(401, "AUTH_KEY_UNREGISTERED"), lost("AUTH_KEY_UNREGISTERED")},
		{tgerr.New(401, "USER_DEACTIVATED_BAN"), lost("USER_DEACTIVATED_BAN")},
		{tgerr.New(400, "FILE_REFERENCE_EXPIRED"), func(err error) bool { return errors.Is(err, telegram.ErrFileReferenceExpired) }},
		{tgerr.New(400, "LIMIT_INVALID"), func(err error) bool { return telegram.IsRPC(err, "LIMIT_INVALID") }},
	} {
		c := &client{}
		if got := c.convert(tc.in); !tc.want(got) {
			t.Errorf("convert(%v) = %#v", tc.in, got)
		}
	}
	if (&client{}).convert(nil) != nil {
		t.Error("convert(nil) is not nil")
	}
}

func TestAuthLossIsReportedOnce(t *testing.T) {
	var reports []string
	c := &client{onAuthLost: func(e *telegram.AuthLostError) { reports = append(reports, e.Reason) }}
	c.convert(tgerr.New(401, "SESSION_REVOKED"))
	c.convert(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	if len(reports) != 1 || reports[0] != "SESSION_REVOKED" {
		t.Errorf("OnAuthLost calls = %v, want one for SESSION_REVOKED", reports)
	}
}

func TestUploadLimitComesFromTheClientConfiguration(t *testing.T) {
	cfg := &tg.HelpAppConfig{Config: &tg.JSONObject{Value: []tg.JSONObjectValue{
		{Key: "upload_premium_speedup_upload", Value: &tg.JSONNumber{Value: 10}},
		{Key: "upload_max_fileparts_default", Value: &tg.JSONNumber{Value: 4000}},
		{Key: "upload_max_fileparts_premium", Value: &tg.JSONNumber{Value: 8000}},
	}}}
	if got := uploadMaxParts(cfg, false); got != 4000 {
		t.Errorf("free: %d parts, want 4000", got)
	}
	if got := uploadMaxParts(cfg, true); got != 8000 {
		t.Errorf("Premium: %d parts, want 8000", got)
	}
	if got := uploadMaxParts(&tg.HelpAppConfig{Config: &tg.JSONObject{}}, false); got != 0 {
		t.Errorf("without the key: %d parts, want 0", got)
	}
}
