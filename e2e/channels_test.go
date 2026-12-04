package e2e

import (
	"slices"
	"testing"

	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram/fake"
)

func TestChannelCreateGivesEachWorkerTwoChannelsWithEveryWorkerAsAdmin(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	bob := s.Telegram.AddAccount(fake.Account{Phone: "+15550002"})
	login(t, s, "alice", "+15550001")
	login(t, s, "bob", "+15550002")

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

func TestChannelSyncMakesANewWorkerMemberAndAdminOfEveryChannel(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	s.Telegram.AddAccount(fake.Account{Phone: "+15550002"})
	carol := s.Telegram.AddAccount(fake.Account{Phone: "+15550003"})
	login(t, s, "alice", "+15550001")
	login(t, s, "bob", "+15550002")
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
