package e2e

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/gramdavtest"
	"gramdav/internal/testenv"
)

// /healthz (ticket 11): the state of the database, the Workers in use and
// backups, for monitoring and for Docker's health check. It answers 200
// while the database is reachable, whatever else it reports.

func TestHealthSummarizesTheDatabaseTheWorkersInUseAndBackups(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1", "w2"), gramdavtest.WithWorkerRefresh(10*time.Millisecond))
	s.Telegram.RevokeSessions(s.Phone("w2"))
	eventually(t, "/healthz reports w2 disabled", func() bool { return strings.Contains(health(t, s), "worker w2 disabled since ") })

	lines := strings.Split(health(t, s), "\n")

	for _, want := range []string{"database: ok", "workers connected: 1"} {
		if !contains(lines, want) {
			t.Errorf("/healthz has no line %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	if !hasPrefix(lines, "backup: off") {
		t.Errorf("/healthz does not report the backups:\n%s", strings.Join(lines, "\n"))
	}
}

func contains(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func hasPrefix(lines []string, prefix string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

func TestHealthAndMetricsAnswer503WhileTheDatabaseIsUnreachable(t *testing.T) {
	s := gramdavtest.Start(t)
	u, err := url.Parse(s.Config.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	db := strings.TrimPrefix(u.Path, "/") // gramdav_test_<hex>: nothing to quote in a literal
	name := pgx.Identifier{db}.Sanitize()
	admin := func(sql string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, os.Getenv(testenv.DatabaseURLEnv))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	expectStatus(t, s.Do(t, "GET", "/healthz", nil, nil, ""), http.StatusOK, "GET /healthz")

	// The database refuses connections, and those gramDAV had are gone.
	admin("ALTER DATABASE " + name + " ALLOW_CONNECTIONS false")
	t.Cleanup(func() { admin("ALTER DATABASE " + name + " ALLOW_CONNECTIONS true") })
	admin("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + db + "'")

	expectStatus(t, s.Do(t, "GET", "/healthz", nil, nil, ""), http.StatusServiceUnavailable, "GET /healthz without the database")
	expectStatus(t, s.Do(t, "GET", "/metrics", nil, nil, ""), http.StatusServiceUnavailable, "GET /metrics without the database")

	admin("ALTER DATABASE " + name + " ALLOW_CONNECTIONS true")
	eventually(t, "/healthz is fine again", func() bool {
		return s.Do(t, "GET", "/healthz", nil, nil, "").Status == http.StatusOK
	})
}
