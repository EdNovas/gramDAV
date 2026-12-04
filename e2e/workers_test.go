package e2e

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/masterkey"
	"gramdav/internal/telegram/fake"
)

func TestWorkerLogsInWithPhoneCodeAndPasswordAndIsListed(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001", Password: "hunter2", DC: 4})

	if _, err := s.CLIInput(t, "+15550001\n"+fake.LoginCode+"\nhunter2\n", "worker", "login", "alice"); err != nil {
		t.Fatalf("worker login: %v", err)
	}

	row := listRow(t, s, "worker", "alice")
	want := map[string]string{"DC": "4", "PREMIUM": "no", "SLICE": "1 GiB", "LIMIT": "2000 MiB", "STATUS": "active"}
	for col, v := range want {
		if row[col] != v {
			t.Errorf("worker list: alice %s = %q, want %q (row %v)", col, row[col], v, row)
		}
	}
}

func TestWorkerLoginRefusesUnregisteredNumbersAndWrongCodesAndStoresNothing(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})

	_, err := s.CLIInput(t, "+15559999\n"+fake.LoginCode+"\n", "worker", "login", "alice")
	if err == nil || !strings.Contains(err.Error(), "does not sign up") {
		t.Errorf("login with an unregistered number: err = %v, want a refusal to sign up", err)
	}
	if _, err := s.CLIInput(t, "+15550001\n00000\n", "worker", "login", "alice"); err == nil {
		t.Error("login with a wrong code succeeded")
	}
	if rows := listRows(t, s, "worker"); len(rows) != 0 {
		t.Errorf("failed logins left Workers behind: %v", rows)
	}
}

func TestSameAccountCannotBeTwoWorkers(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	login(t, s, "alice", "+15550001")

	_, err := s.CLIInput(t, "+15550001\n"+fake.LoginCode+"\n", "worker", "login", "bob")
	if err == nil || !strings.Contains(err.Error(), `already Worker "alice"`) {
		t.Errorf("logging the same account in as bob: err = %v, want it to name alice", err)
	}
}

func TestWorkerSessionIsStoredEncryptedAndServeRefusesAnotherMasterKey(t *testing.T) {
	s := gramdavtest.Start(t)
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	login(t, s, "alice", "+15550001")

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, s.Config.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var session []byte
	if err := conn.QueryRow(ctx, "SELECT session FROM workers WHERE name = 'alice'").Scan(&session); err != nil {
		t.Fatal(err)
	}
	if len(session) == 0 || bytes.Contains(session, []byte(fake.SessionMarker)) {
		t.Fatalf("stored session %q is not encrypted", session)
	}

	s.Stop(t)
	if err := os.Remove(s.Config.MasterKeyFile); err != nil {
		t.Fatal(err)
	}
	if err := masterkey.Generate(s.Config.MasterKeyFile); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := s.CLI(t, "serve")
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "master key") || !strings.Contains(err.Error(), "alice") {
			t.Errorf("serve with another master key: err = %v, want one about alice's session and the master key", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve with another master key is still running")
	}
}

func TestWorkerLimitsAndSliceSizeFollowPremiumChanges(t *testing.T) {
	s := gramdavtest.Start(t,
		gramdavtest.WithWorkerRefresh(10*time.Millisecond),
		gramdavtest.WithConfig(func(c *config.Config) {
			c.Workers = map[string]config.WorkerOverride{"alice": {SliceSize: 3000 << 20}}
		}))
	s.Telegram.AddAccount(fake.Account{Phone: "+15550001"})
	login(t, s, "alice", "+15550001")
	free := map[string]string{"PREMIUM": "no", "SLICE": "2000 MiB", "LIMIT": "2000 MiB"}
	expectRow(t, listRow(t, s, "worker", "alice"), free)

	s.Telegram.SetPremium("+15550001", true)
	eventuallyRow(t, s, "worker", "alice", map[string]string{"PREMIUM": "yes", "SLICE": "3000 MiB", "LIMIT": "4000 MiB"})

	s.Telegram.SetPremium("+15550001", false) // Premium expired
	eventuallyRow(t, s, "worker", "alice", free)
}

func expectRow(t *testing.T, row, want map[string]string) {
	t.Helper()
	for col, v := range want {
		if row[col] != v {
			t.Errorf("%s = %q, want %q (row %v)", col, row[col], v, row)
		}
	}
}

// eventuallyRow waits until `gramdav <kind> list` shows name with the wanted
// columns.
func eventuallyRow(t *testing.T, s *gramdavtest.Server, kind, name string, want map[string]string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		row := listRow(t, s, kind, name)
		ok := true
		for col, v := range want {
			ok = ok && row[col] == v
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s list never showed %s with %v; last row %v", kind, name, want, row)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func login(t *testing.T, s *gramdavtest.Server, name, phone string) {
	t.Helper()
	if _, err := s.CLIInput(t, phone+"\n"+fake.LoginCode+"\n", "worker", "login", name); err != nil {
		t.Fatalf("worker login %s: %v", name, err)
	}
}

// listRow runs `gramdav <kind> list` and returns the row whose first column
// is name, keyed by column header. Columns are separated by two or more
// spaces.
func listRow(t *testing.T, s *gramdavtest.Server, kind, name string) map[string]string {
	t.Helper()
	rows := listRows(t, s, kind)
	for _, r := range rows {
		if r["NAME"] == name {
			return r
		}
	}
	t.Fatalf("%s list has no %s", kind, name)
	return nil
}

var columnSep = regexp.MustCompile(`\s{2,}`)

func listRows(t *testing.T, s *gramdavtest.Server, kind string) []map[string]string {
	t.Helper()
	out, err := s.CLI(t, kind, "list")
	if err != nil {
		t.Fatalf("%s list: %v", kind, err)
	}
	return parseTable(t, out)
}

// parseTable parses a table printed by a list command into rows keyed by
// column header. Columns are separated by two or more spaces.
func parseTable(t *testing.T, out string) []map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	header := columnSep.Split(strings.TrimSpace(lines[0]), -1)
	var rows []map[string]string
	for _, line := range lines[1:] {
		fields := columnSep.Split(strings.TrimSpace(line), -1)
		row := map[string]string{}
		for i, h := range header {
			if i < len(fields) {
				row[h] = fields[i]
			}
		}
		rows = append(rows, row)
	}
	return rows
}
