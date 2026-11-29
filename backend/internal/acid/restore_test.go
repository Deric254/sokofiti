package acid_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/store"
)

// TestBackupDestroyRestore is the durability proof: a real PostgreSQL cluster with WAL archiving takes a base
// backup, keeps working, is crashed and its data directory DELETED, then is rebuilt from the backup plus the
// archived WAL. Afterwards every invariant must hold and the data must equal what was committed before the
// last archive; the unarchived tail is the (measured) data-loss window.
//
// Needs the PostgreSQL 16 server binaries (initdb, pg_ctl, pg_basebackup) and the PostGIS/pgvector packages:
// set ACID_PG_BIN=/usr/lib/postgresql/16/bin. Skipped otherwise. Run in the nightly job and by `make acid`.
func TestBackupDestroyRestore(t *testing.T) {
	bin := os.Getenv("ACID_PG_BIN")
	if bin == "" {
		t.Skip("ACID_PG_BIN not set (PostgreSQL server binaries needed)")
	}
	root, err := os.MkdirTemp("", "acid-restore-") // not t.TempDir(): its parents are private, and PostgreSQL may run as another user
	must0(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	data, base, arch, sock := filepath.Join(root, "data"), filepath.Join(root, "base"), filepath.Join(root, "arch"), filepath.Join(root, "sock")
	for _, d := range []string{arch, sock} {
		must0(t, os.MkdirAll(d, 0o777))
		_ = os.Chmod(d, 0o777)
	}
	_ = os.Chmod(root, 0o777)
	port := freePort(t)

	asPG := func(cmd string) string { // PostgreSQL refuses to run as root
		var c *exec.Cmd
		if os.Getuid() == 0 {
			c = exec.Command("su", "postgres", "-c", cmd)
		} else {
			c = exec.Command("sh", "-c", cmd)
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s\n%s\n%v", cmd, out, err)
		}
		return string(out)
	}
	conf := fmt.Sprintf(`
port = %d
listen_addresses = '127.0.0.1'
unix_socket_directories = '%s'
synchronous_commit = on
fsync = on
full_page_writes = on
wal_level = replica
max_wal_senders = 3
archive_mode = on
archive_timeout = 5
archive_command = 'test ! -f %s/%%f && cp %%p %s/%%f'
`, port, sock, arch, arch)
	start := func() {
		asPG(fmt.Sprintf(`%s/pg_ctl -D %s -l %s/log -w start`, bin, data, root))
	}
	url := fmt.Sprintf("postgres://postgres@127.0.0.1:%d/sokofiti?sslmode=disable", port)

	asPG(fmt.Sprintf(`%s/initdb -D %s -A trust -U postgres >/dev/null`, bin, data))
	appendFile(t, filepath.Join(data, "postgresql.conf"), conf)
	start()
	t.Cleanup(func() {
		_ = exec.Command("sh", "-c", fmt.Sprintf(`su postgres -c '%s/pg_ctl -D %s -m immediate stop' 2>/dev/null; true`, bin, data)).Run()
	})
	asPG(fmt.Sprintf(`psql -h 127.0.0.1 -p %d -U postgres -qc 'CREATE DATABASE sokofiti'`, port))
	for _, ext := range []string{"postgis", "vector", "pg_trgm"} {
		asPG(fmt.Sprintf(`psql -h 127.0.0.1 -p %d -U postgres -d sokofiti -qc 'CREATE EXTENSION %s'`, port, ext))
	}

	live := newRigURL(t, url)
	live.richWorld()

	asPG(fmt.Sprintf(`%s/pg_basebackup -h 127.0.0.1 -p %d -U postgres -D %s -X none --checkpoint=fast`, bin, port, base))

	// life goes on after the backup: more money moves, all of it must survive via the archived WAL
	seller := live.seller()
	live.fund(seller, 1234*shilling)
	live.must(live.lock(seller, 34*shilling, "after-backup"))
	live.invariantsHold()
	want := live.dump()
	wantBal, wantLocked := live.balances(seller)

	asPG(fmt.Sprintf(`psql -h 127.0.0.1 -p %d -U postgres -qAtc 'SELECT pg_switch_wal()' >/dev/null`, port))
	waitArchived(t, live, 20*time.Second)

	// the unarchived tail: committed, durable on the primary's disk, but not yet shipped. This is what a
	// total loss of the machine costs, and it is bounded by archive_timeout.
	live.fund(seller, 99*shilling)
	tailAt := time.Now()

	// disaster: crash and delete the data directory
	asPG(fmt.Sprintf(`%s/pg_ctl -D %s -m immediate stop`, bin, data))
	live.st.Close()
	must0(t, os.RemoveAll(data))

	// restore: base backup + archived WAL, replay to the end of the archive
	t0 := time.Now()
	must0(t, exec.Command("cp", "-a", base, data).Run())
	asPG(fmt.Sprintf(`chmod 700 %s && touch %s/recovery.signal`, data, data))
	appendFile(t, filepath.Join(data, "postgresql.conf"), fmt.Sprintf("\nrestore_command = 'cp %s/%%f %%p'\n", arch))
	start()
	waitReady(t, url, 60*time.Second)
	rto := time.Since(t0)

	st, err2 := store.Open(context.Background(), strings.Replace(url, "/sokofiti?", "/sokofiti?search_path="+schemaOf(t, live)+",public&", 1))
	must0(t, err2)
	defer st.Close()
	restored := &rig{t: t, st: st}
	restored.invariantsHold()
	diffDumps(t, "restore", want, restored.dump())
	if a, l := restored.balances(seller); a != wantBal || l != wantLocked {
		t.Fatalf("restored balance %d/%d, committed-and-archived was %d/%d", a, l, wantBal, wantLocked)
	}
	if n := restored.q(`SELECT count(*) FROM wallet_ledger WHERE seller_id = $1 AND available_delta = $2`, seller, 99*shilling); n != 0 {
		t.Fatalf("the unarchived tail unexpectedly survived: it should be the measured loss window")
	}
	t.Logf("MEASURED: restore + WAL replay took %s (small test database: not a production RTO); the unarchived tail written %s before the crash was lost, which is the RPO window (bounded by archive_timeout, 5s here, 60s configured in production)",
		rto.Round(10*time.Millisecond), time.Since(tailAt).Round(time.Millisecond))
}

func must0(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	must0(t, err)
	defer f.Close()
	_, err = f.WriteString(s)
	must0(t, err)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must0(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitArchived(t *testing.T, r *rig, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		var n int64
		_ = r.st.DB.QueryRow(`SELECT archived_count FROM pg_stat_archiver`).Scan(&n)
		var failed int64
		_ = r.st.DB.QueryRow(`SELECT failed_count FROM pg_stat_archiver`).Scan(&failed)
		if n > 0 && failed == 0 {
			time.Sleep(500 * time.Millisecond)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("WAL archiving did not complete: check archive_command")
}

func waitReady(t *testing.T, url string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		st, err := store.Open(context.Background(), url)
		if err == nil {
			var inRecovery bool
			_ = st.DB.QueryRow(`SELECT pg_is_in_recovery()`).Scan(&inRecovery)
			st.Close()
			if !inRecovery {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("restored cluster did not come up out of recovery")
}

// schemaOf returns the schema the live rig used (its connection string carries search_path).
func schemaOf(t *testing.T, r *rig) string {
	t.Helper()
	i := strings.Index(r.url, "search_path=")
	if i < 0 {
		t.Fatal("rig has no schema")
	}
	s := r.url[i+len("search_path="):]
	if j := strings.IndexAny(s, "&"); j >= 0 {
		s = s[:j]
	}
	s = strings.TrimSuffix(strings.ReplaceAll(s, "%2C", ","), ",public")
	return s
}
