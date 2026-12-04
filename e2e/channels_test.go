package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram/fake"
)

func TestChannelCreateGivesEachWorkerTwoChannelsWithEveryWorkerAsAdmin(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	bob := s.Telegram.AddAccount(fake.Account{Phone: "+15550002"})
	login(t, s, "alice", "+15550001")
	login(t, s, "bob", "+15550002")
	s.Stop(t)

	if _, err := s.CLI(t, "channel", "create"); err != nil {
		t.Fatalf("channel create: %v", err)
	}

	channels := s.Telegram.Channels()
	if len(channels) != 4 {
		t.Fatalf("Telegram has %d channels, want 2 per Worker", len(channels))
	}
	created := map[int64]int{}
	for _, ch := range channels {
		created[ch.Creator]++
		for _, u := range []int64{alice, bob} {
			if !slices.Contains(ch.Admins, u) {
				t.Errorf("channel %q: user %d is not an admin (admins %v)", ch.Title, u, ch.Admins)
			}
		}
	}
	if created[alice] != 2 || created[bob] != 2 {
		t.Errorf("channels created per user = %v, want 2 each", created)
	}
	rows := listRows(t, s, "channel")
	if len(rows) != 4 {
		t.Fatalf("channel list shows %d channels, want 4: %v", len(rows), rows)
	}
	for _, r := range rows {
		expectRow(t, r, map[string]string{"WRITABLE": "yes", "MEMBERS": "alice,bob"})
	}

	// Every Worker already has its two channels: running it again creates none.
	if _, err := s.CLI(t, "channel", "create"); err != nil {
		t.Fatalf("second channel create: %v", err)
	}
	if n := len(s.Telegram.Channels()); n != 4 {
		t.Errorf("after a second channel create Telegram has %d channels, want still 4", n)
	}
}

func TestWorkerWhoseAuthorizationIsLostIsDisabledWithItsChannels(t *testing.T) {
	for name, tc := range map[string]struct {
		lose   func(f *fake.Telegram, phone string)
		reason string
	}{
		"session revoked": {(*fake.Telegram).RevokeSessions, "session revoked"},
		"account banned":  {(*fake.Telegram).Ban, "account banned"},
	} {
		t.Run(name, func(t *testing.T) {
			s := gramdavtest.Start(t, gramdavtest.WithWorkers("alice", "bob"), gramdavtest.WithWorkerRefresh(10*time.Millisecond))

			tc.lose(s.Telegram, s.Phone("alice"))

			eventually(t, "alice is listed as disabled", func() bool {
				status := listRow(t, s, "worker", "alice")["STATUS"]
				return strings.HasPrefix(status, "disabled") && strings.Contains(status, tc.reason)
			})
			expectRow(t, listRow(t, s, "worker", "bob"), map[string]string{"STATUS": "active"})
			for _, r := range listRows(t, s, "channel") {
				want := map[string]string{"alice": "no", "bob": "yes"}[r["CREATOR"]]
				if r["WRITABLE"] != want {
					t.Errorf("channel %s created by %s: WRITABLE = %q, want %q", r["TITLE"], r["CREATOR"], r["WRITABLE"], want)
				}
			}
			health := s.Do(t, "GET", "/healthz", nil, nil, "")
			if !strings.Contains(health.Body, "alice") || !strings.Contains(health.Body, tc.reason) {
				t.Errorf("/healthz does not report alice as disabled (%s):\n%s", tc.reason, health.Body)
			}
		})
	}
}

// eventually waits up to 10 seconds for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestChannelSyncMakesANewWorkerMemberAndAdminOfEveryChannel(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	s.Telegram.AddAccount(fake.Account{Phone: "+15550002"})
	carol := s.Telegram.AddAccount(fake.Account{Phone: "+15550003"})
	login(t, s, "alice", "+15550001")
	login(t, s, "bob", "+15550002")
	s.Stop(t)
	if _, err := s.CLI(t, "channel", "create"); err != nil {
		t.Fatalf("channel create: %v", err)
	}

	login(t, s, "carol", "+15550003")
	if _, err := s.CLI(t, "channel", "sync"); err != nil {
		t.Fatalf("channel sync: %v", err)
	}

	for _, ch := range s.Telegram.Channels() {
		if !slices.Contains(ch.Admins, carol) {
			t.Errorf("channel %q: carol is not an admin (admins %v)", ch.Title, ch.Admins)
		}
		if ch.Creator == carol {
			t.Errorf("channel sync created channel %q for carol", ch.Title)
		}
	}
	for _, r := range listRows(t, s, "channel") {
		if r["MEMBERS"] != "alice,bob,carol" {
			t.Errorf("channel %s members = %q, want alice,bob,carol", r["TITLE"], r["MEMBERS"])
		}
	}
	// Nothing is left to do: a second sync succeeds.
	if _, err := s.CLI(t, "channel", "sync"); err != nil {
		t.Errorf("second channel sync: %v", err)
	}
}

func TestChannelCommandsAreRefusedWhileServeRunsAndRunOnceItStops(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	carol := s.Telegram.AddAccount(fake.Account{Phone: "+15550003"})
	login(t, s, "alice", "+15550001")

	_, err := s.CLI(t, "channel", "create")

	if err == nil || !strings.Contains(err.Error(), "stop `gramdav serve`") {
		t.Errorf("channel create while serve runs: err = %v, want one asking to stop gramdav serve first", err)
	}
	if n := len(s.Telegram.Channels()); n != 0 {
		t.Errorf("channel create while serve runs made %d channels, want none", n)
	}

	s.Stop(t)
	if _, err := s.CLI(t, "channel", "create"); err != nil {
		t.Fatalf("channel create with serve stopped: %v", err)
	}
	s.Restart(t)
	login(t, s, "carol", "+15550003")

	_, err = s.CLI(t, "channel", "sync")

	if err == nil || !strings.Contains(err.Error(), "stop `gramdav serve`") {
		t.Errorf("channel sync while serve runs: err = %v, want one asking to stop gramdav serve first", err)
	}
	for _, ch := range s.Telegram.Channels() {
		if slices.Contains(ch.Admins, carol) {
			t.Errorf("channel sync while serve runs made carol an admin of %q", ch.Title)
		}
	}
}

func TestASecondServeOnTheSameDatabaseIsRefused(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("alice"))

	err := s.OpenSecond(t)

	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second gramdav serve: err = %v, want one saying serve is already running", err)
	}
	s.Stop(t)
	if err := s.OpenSecond(t); err != nil {
		t.Errorf("gramdav serve after the first stopped: %v", err)
	}
}
