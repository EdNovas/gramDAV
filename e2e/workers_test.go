package e2e

import (
	"regexp"
	"strings"
	"testing"

	"gramdav/internal/gramdavtest"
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
