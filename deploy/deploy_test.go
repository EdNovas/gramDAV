// Package deploy holds gramDAV's deployment artifacts: the systemd unit
// (gramdav.service) and the Docker Compose setup (docker/); the Dockerfile
// is at the repository root. These tests check them statically: systemd and
// Docker cannot run here. docs/deploy.md tells the admin how to check them
// for real (systemd-analyze verify, docker compose up and the health check).
package deploy_test

import (
	"bufio"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gramdav/internal/config"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// unit is a parsed systemd unit file: section -> key -> values, in order.
type unit map[string]map[string][]string

// parseUnit parses a unit file, failing on anything that is not a
// comment, a blank line, a section header or Key=Value inside a section.
func parseUnit(t *testing.T, path string) unit {
	t.Helper()
	u := unit{}
	section := ""
	sc := bufio.NewScanner(strings.NewReader(read(t, path)))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
			if _, dup := u[section]; dup {
				t.Fatalf("%s:%d: section [%s] appears twice", path, n, section)
			}
			u[section] = map[string][]string{}
		default:
			key, value, ok := strings.Cut(line, "=")
			if !ok || section == "" || strings.HasSuffix(line, `\`) {
				t.Fatalf("%s:%d: not Key=Value in a section: %q", path, n, line)
			}
			u[section][key] = append(u[section][key], value)
		}
	}
	for s := range u {
		if !slices.Contains([]string{"Unit", "Service", "Install"}, s) {
			t.Errorf("%s: unexpected section [%s]", path, s)
		}
	}
	return u
}

// one returns the single value of key in section.
func (u unit) one(t *testing.T, section, key string) string {
	t.Helper()
	v := u[section][key]
	if len(v) != 1 {
		t.Errorf("[%s] %s is set %d times, want once", section, key, len(v))
		return ""
	}
	return v[0]
}

// list returns every space-separated value of key in section.
func (u unit) list(section, key string) []string {
	var all []string
	for _, v := range u[section][key] {
		all = append(all, strings.Fields(v)...)
	}
	return all
}

func TestSystemdUnitServesAsAnUnprivilegedUserOnceTheNetworkIsUpAndRestartsOnFailure(t *testing.T) {
	u := parseUnit(t, "gramdav.service")

	if u.one(t, "Unit", "Description") == "" {
		t.Error("[Unit] Description is empty")
	}
	for _, key := range []string{"After", "Wants"} {
		if !slices.Contains(u.list("Unit", key), "network-online.target") {
			t.Errorf("[Unit] %s does not name network-online.target: serve connects to Telegram and PostgreSQL at once", key)
		}
	}
	if typ := u.one(t, "Service", "Type"); typ != "exec" && typ != "simple" {
		t.Errorf("[Service] Type=%s, want exec (serve runs in the foreground)", typ)
	}
	if got, want := u.one(t, "Service", "ExecStart"), "/usr/local/bin/gramdav serve -config /etc/gramdav/gramdav.toml"; got != want {
		t.Errorf("[Service] ExecStart=%s, want %s (the paths docs/deploy.md installs to)", got, want)
	}
	for _, key := range []string{"User", "Group"} {
		if got := u.one(t, "Service", key); got != "gramdav" {
			t.Errorf("[Service] %s=%s, want gramdav", key, got)
		}
	}
	if got := u.one(t, "Service", "Restart"); got != "on-failure" {
		t.Errorf("[Service] Restart=%s, want on-failure", got)
	}
	// serve lets requests finish for up to 30 s after SIGTERM, then stops
	// uploads and closes Workers: give it well over that before SIGKILL.
	stop, err := time.ParseDuration(u.one(t, "Service", "TimeoutStopSec"))
	if err != nil || stop < time.Minute {
		t.Errorf("[Service] TimeoutStopSec=%s, want at least 1m (%v)", u.one(t, "Service", "TimeoutStopSec"), err)
	}
	if got := u.list("Install", "WantedBy"); !slices.Contains(got, "multi-user.target") {
		t.Errorf("[Install] WantedBy=%v, want multi-user.target", got)
	}
}

func TestSystemdUnitLetsServeWriteWhereTheExampleConfigPutsItsFiles(t *testing.T) {
	u := parseUnit(t, "gramdav.service")
	if got := u.one(t, "Service", "ProtectSystem"); got != "strict" {
		t.Fatalf("[Service] ProtectSystem=%s; this test assumes strict (a read-only file system but for the paths below)", got)
	}
	state := "/var/lib/" + u.one(t, "Service", "StateDirectory")
	cfg, err := config.Load(filepath.Join("..", "gramdav.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for what, path := range map[string]string{
		"master_key_file":  filepath.Dir(cfg.MasterKeyFile),
		"upload.spool_dir": cfg.Upload.SpoolDir,
	} {
		if path != state && !strings.HasPrefix(path, state+"/") {
			t.Errorf("the example config's %s is in %s, outside the unit's StateDirectory %s: serve could not write there", what, path, state)
		}
	}
	var writable []string
	for _, p := range u.list("Service", "ReadWritePaths") {
		writable = append(writable, strings.TrimPrefix(p, "-"))
	}
	if !slices.Contains(writable, cfg.Backup.Dir) {
		t.Errorf("the example config backs up into %s, which the unit's ReadWritePaths %v does not make writable", cfg.Backup.Dir, writable)
	}
}

// buildCommand matches the go build command line that makes the gramdav
// binary; group 1 is its flags.
var buildCommand = regexp.MustCompile(`CGO_ENABLED=0 (?:GOOS=\S+ GOARCH=\S+ )?go build (.*?) -o \S+ \./cmd/gramdav`)

func TestTheDockerImageRunsTheSameBinaryAsABareLinuxInstall(t *testing.T) {
	dockerfile := read(t, filepath.Join("..", "Dockerfile"))
	deployDoc := read(t, filepath.Join("..", "docs", "deploy.md"))

	inImage := buildCommand.FindStringSubmatch(dockerfile)
	if inImage == nil {
		t.Fatal("the Dockerfile builds no static gramdav binary (CGO_ENABLED=0 go build ... ./cmd/gramdav)")
	}
	bare := buildCommand.FindAllStringSubmatch(deployDoc, -1)
	if len(bare) == 0 {
		t.Fatal("docs/deploy.md shows no command that builds the binary")
	}
	for _, b := range bare {
		if b[1] != inImage[1] {
			t.Errorf("docs/deploy.md builds with %q, the Dockerfile with %q: not the same binary", b[1], inImage[1])
		}
	}
	for _, want := range []string{
		`ENTRYPOINT ["/usr/local/bin/gramdav"]`,
		`CMD ["serve"]`,
		"USER gramdav",
		"postgresql-client-${PG_MAJOR}", // pg_dump and pg_restore for backups
	} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("the Dockerfile has no %s", want)
		}
	}
	// Docker reads a line ending in a backslash together with the next one.
	instructions := strings.ReplaceAll(dockerfile, "\\\n", " ")
	health := regexp.MustCompile(`(?m)^HEALTHCHECK .*http://127\.0\.0\.1:(\d+)/healthz`).FindStringSubmatch(instructions)
	expose := regexp.MustCompile(`(?m)^EXPOSE (\d+)$`).FindStringSubmatch(instructions)
	if health == nil || expose == nil || health[1] != expose[1] {
		t.Errorf("the Dockerfile's HEALTHCHECK (%v) does not ask /healthz on the port it EXPOSEs (%v)", health, expose)
	}
}

func TestTheComposeFileAndItsConfigFitTogetherAndWithTheImage(t *testing.T) {
	compose := read(t, filepath.Join("docker", "compose.yaml"))
	dockerfile := read(t, filepath.Join("..", "Dockerfile"))
	cfg, err := config.Load(filepath.Join("docker", "gramdav.toml"))
	if err != nil {
		t.Fatalf("docker/gramdav.toml: %v", err)
	}

	host, port, err := net.SplitHostPort(cfg.HTTP.Listen)
	if err != nil || (host != "" && host != "0.0.0.0") {
		t.Errorf("docker/gramdav.toml listens on %q; inside a container it must listen on all addresses", cfg.HTTP.Listen)
	}
	if !strings.Contains(dockerfile, "EXPOSE "+port+"\n") {
		t.Errorf("docker/gramdav.toml listens on port %s, which the Dockerfile does not EXPOSE", port)
	}
	if !regexp.MustCompile(`"127\.0\.0\.1:\d+:` + port + `"`).MatchString(compose) {
		t.Errorf("compose.yaml does not publish port %s on 127.0.0.1 only (TLS belongs in a reverse proxy in front)", port)
	}

	db, err := url.Parse(cfg.Database.URL)
	if err != nil || db.Hostname() == "" {
		t.Fatalf("docker/gramdav.toml: database url %q: %v", cfg.Database.URL, err)
	}
	for _, service := range []string{"gramdav", db.Hostname()} {
		if !regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(service) + `:$`).MatchString(compose) {
			t.Errorf("compose.yaml has no service %q", service)
		}
	}

	// What the container writes must be on volumes, not in the container.
	mounts := regexp.MustCompile(`(?m)^      - (\S+):(/\S+?)(:ro)?$`).FindAllStringSubmatch(compose, -1)
	mounted := func(path string) bool {
		return slices.ContainsFunc(mounts, func(m []string) bool { return path == m[2] || strings.HasPrefix(path, m[2]+"/") })
	}
	for what, path := range map[string]string{
		"master_key_file":  cfg.MasterKeyFile,
		"upload.spool_dir": cfg.Upload.SpoolDir,
		"backup.dir":       cfg.Backup.Dir,
		"the config file":  "/etc/gramdav/gramdav.toml",
	} {
		if !mounted(path) {
			t.Errorf("%s (%s) is on no volume of compose.yaml %v", what, path, mounts)
		}
	}
	if cfg.Backup.PgDump != "pg_dump" {
		t.Errorf("docker/gramdav.toml runs %q; the image has pg_dump on PATH", cfg.Backup.PgDump)
	}
	if !strings.Contains(compose, "stop_grace_period:") {
		t.Error("compose.yaml keeps Docker's 10-second stop timeout; serve needs up to 30 s to let requests finish")
	}
}

func TestTheRestoreDocUsesTheComposeServicesAndBackupMount(t *testing.T) {
	restore := read(t, filepath.Join("..", "docs", "restore.md"))
	for _, want := range []string{
		"deploy/docker/compose.yaml",
		"docker compose stop gramdav",
		"docker compose run --rm --entrypoint pg_restore gramdav",
		"docker compose exec db ",
		"@db/gramdav",
		"/backups/gramdav-",
	} {
		if !strings.Contains(restore, want) {
			t.Errorf("docs/restore.md has no %q", want)
		}
	}
}

// TestTheDeploymentDocCoversEverythingTheSpecAsksFor checks for each item
// of spec "部署文档必须包含" and ticket 11 a phrase that only a section
// covering it contains.
func TestTheDeploymentDocCoversEverythingTheSpecAsksFor(t *testing.T) {
	doc := read(t, filepath.Join("..", "docs", "deploy.md"))
	for item, phrases := range map[string][]string{
		"rclone remote":                       {"vendor = nextcloud", "nextcloud_chunk_size = 64M", "/dav/files/"},
		"--transfers at most the Workers":     {"--transfers", "不超过 Worker 数"},
		"rclone mount":                        {"rclone mount", "--vfs-cache-mode full"},
		"mergerfs NC branch":                  {"mergerfs", "=NC", "category.create"},
		"rclone move from the local branch":   {"rclone move /mnt/local"},
		"refresh the mount after rclone move": {"vfs/refresh"},
		"TLS in a reverse proxy":              {"TLS", "反向代理"},
		"master key offline copy":             {"主密钥", "离线副本"},
		"backups on another disk":             {"另一块物理盘"},
		"restoring a backup":                  {"restore.md"},
		"gramdav restore is not that":         {"gramdav restore", "保留期"},
		"Workers and channels":                {"gramdav worker login", "gramdav channel create", "gramdav channel sync"},
		"no server-side copy":                 {"rclone copy gramdav:a gramdav:b", "501"},
		"free accounts are throttled":         {"FLOOD_PREMIUM_WAIT", "Premium"},
		"switching and multi-Worker reads":    {"滥用", "multi_worker"},
		"systemd":                             {"deploy/gramdav.service", "systemd-analyze verify"},
		"Docker":                              {"deploy/docker/compose.yaml", "docker compose up"},
		"health and metrics":                  {"/healthz", "/metrics", "metrics.md"},
	} {
		for _, p := range phrases {
			if !strings.Contains(doc, p) {
				t.Errorf("docs/deploy.md does not cover %s: no %q", item, p)
			}
		}
	}
}
