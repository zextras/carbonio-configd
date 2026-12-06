// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package services

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zextras/carbonio-configd/internal/sys"
	"github.com/zextras/carbonio-configd/internal/sys/systest"
)

// --- stopMysqldByPidFile ---

// --- flushAppserverDBDirtyPages ---

func TestFlushAppserverDBDirtyPages_LoadConfigFails(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	ctl.loadConfig = func() (map[string]string, error) {
		return nil, fmt.Errorf("test error")
	}

	// Should not panic
	ctl.flushAppserverDBDirtyPages(context.Background())
}

func TestFlushAppserverDBDirtyPages_EmptyPassword(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{}, nil
	}

	// Should not panic when password is empty
	ctl.flushAppserverDBDirtyPages(context.Background())
}

func TestFlushAppserverDBDirtyPages_WithPassword(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	mysqlBin := filepath.Join(tmp, "mysql")
	writeExecutable(t, mysqlBin, []byte("#!/bin/sh\nexit 0\n"))

	ctl.p.bin = tmp

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{
			"zimbra_mysql_password": "testpass",
		}, nil
	}

	ctl.flushAppserverDBDirtyPages(context.Background())
}

func TestFlushAppserverDBDirtyPages_CmdFails(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	mysqlBin := filepath.Join(tmp, "mysql")
	script := "#!/bin/sh\nif [ \"$1\" = \"-e\" ]; then echo 'error' >&2; exit 1; fi\nexit 0\n"
	writeExecutable(t, mysqlBin, []byte(script))

	ctl.p.bin = tmp

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{
			"zimbra_mysql_password": "testpass",
		}, nil
	}

	ctl.flushAppserverDBDirtyPages(context.Background())
}

// --- spawnMysqldSafe ---

func TestSpawnMysqldSafe_EmptyDefaultsFile(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	err := ctl.spawnMysqldSafe(context.Background(), "test", "", "/dev/null", "/tmp/test.pid")
	if err == nil {
		t.Fatal("expected error when defaults file is empty")
	}
}

func TestSpawnMysqldSafe_AlreadyRunning(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "mysql.pid")
	self := os.Getpid()
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", self)), 0o644); err != nil {
		t.Fatal(err)
	}

	err := ctl.spawnMysqldSafe(context.Background(), "test-db",
		"/etc/my.cnf", "/tmp/err.log", pidFile)
	if err != nil {
		t.Fatalf("expected nil when pidfile shows running, got %v", err)
	}
}

func TestSpawnMysqldSafe_LogFileError(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "mysql.pid")
	if err := os.WriteFile(pidFile, []byte("999999998\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctl.p.log = "/proc/nonexistent-dir-for-test/mysqld"

	ctl.p.appserverDBPidFile = pidFile

	err := ctl.spawnMysqldSafe(context.Background(), "test-db", "/tmp/my.cnf", "/tmp/err.log", pidFile)
	if err == nil {
		t.Fatal("expected error for inaccessible log path")
	}
}

func TestSpawnMysqldSafe_WithErrLog(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	if testing.Short() {
		t.Skip("slow: may invoke real system commands")
	}
	tmp := t.TempDir()

	pidFile := filepath.Join(tmp, "mysql.pid")
	if err := os.WriteFile(pidFile, []byte("999999998\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctl.p.appserverDBPidFile = pidFile

	fakeMysqldSafe := filepath.Join(tmp, "mysqld_safe")
	writeExecutable(t, fakeMysqldSafe, []byte("#!/bin/sh\nexit 0\n"))

	ctl.p.mysqldSafeBin = fakeMysqldSafe

	ctl.p.log = filepath.Join(tmp, "log")
	if err := os.MkdirAll(ctl.p.log, 0o755); err != nil {
		t.Fatal(err)
	}

	err := ctl.spawnMysqldSafe(context.Background(), "test-db", "/tmp/my.cnf", "/tmp/err.log", pidFile)
	if err != nil {
		t.Logf("spawnMysqldSafe with errlog: %v", err)
	}
}

func TestSpawnMysqldSafe_NoErrLog(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	if testing.Short() {
		t.Skip("slow: may invoke real system commands")
	}
	tmp := t.TempDir()

	pidFile := filepath.Join(tmp, "mysql.pid")
	if err := os.WriteFile(pidFile, []byte("999999998\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctl.p.appserverDBPidFile = pidFile

	fakeMysqldSafe := filepath.Join(tmp, "mysqld_safe")
	writeExecutable(t, fakeMysqldSafe, []byte("#!/bin/sh\nexit 0\n"))

	ctl.p.mysqldSafeBin = fakeMysqldSafe

	ctl.p.log = filepath.Join(tmp, "log")
	if err := os.MkdirAll(ctl.p.log, 0o755); err != nil {
		t.Fatal(err)
	}

	err := ctl.spawnMysqldSafe(context.Background(), "test-db", "/tmp/my.cnf", "", pidFile)
	if err != nil {
		t.Logf("spawnMysqldSafe no errlog: %v", err)
	}
}

// --- startMysqld / stopMysqld ---

func TestStopAppserverDB_MissingPidfile(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	ctl.p.appserverDBPidFile = filepath.Join(tmp, "missing.pid")

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{}, nil
	}

	err := ctl.stopMysqldService(context.Background(), ctl.registry[svcAppserverDB])
	if err != nil {
		t.Fatalf("expected nil for missing pidfile, got %v", err)
	}
}

func TestStartAppserverDB_LoadConfigFails(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	ctl.loadConfig = func() (map[string]string, error) {
		return nil, fmt.Errorf("test error")
	}

	err := ctl.startMysqld(context.Background(), ctl.registry[svcAppserverDB])
	if err == nil {
		t.Fatal("expected error when ctl.loadConfig fails")
	}
}

func TestStartAppserverDB_LoadConfigOk(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	if testing.Short() {
		t.Skip("slow: may invoke real system commands")
	}
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "mysql.pid")
	self := os.Getpid()
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", self)), 0o644); err != nil {
		t.Fatal(err)
	}

	ctl.p.appserverDBPidFile = pidFile

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{"mysql_mycnf": "/tmp/test.cnf"}, nil
	}

	err := ctl.startMysqld(context.Background(), ctl.registry[svcAppserverDB])
	if err != nil {
		t.Logf("startMysqld: %v (may fail if mysqld_safe not available)", err)
	}
}

func TestStartAppserverDB_WithConfig(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	if testing.Short() {
		t.Skip("slow: may invoke real system commands")
	}
	tmp := t.TempDir()

	pidFile := filepath.Join(tmp, "mysql.pid")
	if err := os.WriteFile(pidFile, []byte("999999998\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctl.p.appserverDBPidFile = pidFile

	ctl.loadConfig = func() (map[string]string, error) {
		return map[string]string{
			"mysql_mycnf":      "/tmp/my.cnf",
			"mysql_errlogfile": "/tmp/err.log",
		}, nil
	}

	fakeMysqldSafe := filepath.Join(tmp, "mysqld_safe")
	writeExecutable(t, fakeMysqldSafe, []byte("#!/bin/sh\nexit 0\n"))

	ctl.p.mysqldSafeBin = fakeMysqldSafe

	ctl.p.log = filepath.Join(tmp, "log")
	if err := os.MkdirAll(ctl.p.log, 0o755); err != nil {
		t.Fatal(err)
	}

	err := ctl.startMysqld(context.Background(), ctl.registry[svcAppserverDB])
	t.Logf("startMysqld: %v", err)
}

// --- stopMysqldService ---

func TestStopAntispamDB_MissingPidfile(t *testing.T) {
	t.Parallel()

	ctl := newRealController(t)

	tmp := t.TempDir()
	ctl.p.antispamDBPidFile = filepath.Join(tmp, "missing.pid")

	err := ctl.stopMysqldService(context.Background(), ctl.registry[svcAntispamDB])
	if err != nil {
		t.Fatalf("expected nil for missing pidfile, got %v", err)
	}
}

// --- CO-4986: one mysqld_safe per start, bounded flush queries ---

// mysqldSafeStarts counts the mysqld_safe spawns the fake Exec saw.
func mysqldSafeStarts(ctl *Controller, f *systest.Fakes) int {
	n := 0

	for _, l := range f.Rec.Strings() {
		if strings.HasPrefix(l, "exec.start "+ctl.p.mysqldSafeBin) {
			n++
		}
	}

	return n
}

// mysqldSafeController is a fake legacy-mode Controller whose localconfig
// points appserver-db at its defaults file.
func mysqldSafeController(t *testing.T) (*Controller, *systest.Fakes, string) {
	t.Helper()

	mycnf := "/opt/zextras/conf/my.cnf"
	ctl, f := newFakeController(t, WithConfigLoader(func() (map[string]string, error) {
		return map[string]string{"mysql_mycnf": mycnf}, nil
	}))
	f.FS.PutDir(ctl.p.log, 0o755)

	return ctl, f, mycnf
}

// addMysqldSafe puts a live mysqld_safe wrapper of mycnf in the fake process
// table, as the kernel shows the script: argv0 is the shell.
func addMysqldSafe(ctl *Controller, f *systest.Fakes, pid int, mycnf string) {
	f.Proc.Add(sys.ProcEntry{
		PID:  pid,
		Argv: []string{"/bin/sh", ctl.p.mysqldSafeBin, "--defaults-file=" + mycnf, "--external-locking"},
	})
}

// afterFakeTime runs fn once the fake clock has moved d past start.
func afterFakeTime(f *systest.Fakes, start time.Time, d time.Duration, fn func()) {
	go func() {
		for f.Clock.Now().Sub(start) < d {
			time.Sleep(time.Millisecond)
		}

		fn()
	}()
}

func TestSpawnMysqldSafe_RunningWrapperGetsNoTwin(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	addMysqldSafe(ctl, f, 400, mycnf)
	pumpClock(t, f.Clock, time.Second)

	start := f.Clock.Now()

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))

	assert.Zero(t, mysqldSafeStarts(ctl, f), "a starting mysqld_safe (no pidfile yet) must not get a twin")
	assert.GreaterOrEqual(t, f.Clock.Now().Sub(start), mysqldStartTimeout, "waited for its server, bounded")
}

func TestSpawnMysqldSafe_RunningWrapperServerComesUp(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	addMysqldSafe(ctl, f, 400, mycnf)
	pumpClock(t, f.Clock, time.Second)

	start := f.Clock.Now()

	afterFakeTime(f, start, 5*time.Second, func() {
		addDB(ctl, f, dbPID)
		f.FS.Put(ctl.p.appserverDBPidFile, []byte("500\n"), 0o644)
	})

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))

	assert.Zero(t, mysqldSafeStarts(ctl, f))
	assert.Less(t, f.Clock.Now().Sub(start), mysqldStartTimeout, "returned once the server was up")
}

// A start right after a stop can find the old mysqld_safe still in its
// shutdown tail: once it exits with no server, a new one must be spawned.
func TestSpawnMysqldSafe_RespawnsWhenRunningWrapperExits(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	addMysqldSafe(ctl, f, 400, mycnf)
	f.Exec.OnPath(ctl.p.mysqldSafeBin, func(*sys.Cmd) (sys.Result, error) {
		addDB(ctl, f, dbPID)
		f.FS.Put(ctl.p.appserverDBPidFile, []byte("500\n"), 0o644)

		return sys.Result{}, nil
	})
	ctl.withBlockingStart()
	pumpClock(t, f.Clock, time.Second)

	afterFakeTime(f, f.Clock.Now(), time.Second, func() { f.Proc.Remove(400) })

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))

	assert.Equal(t, 1, mysqldSafeStarts(ctl, f))
}

func TestSpawnMysqldSafe_OtherDefaultsFileDoesNotSkip(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	addMysqldSafe(ctl, f, 400, ctl.p.conf+"/antispam-my.cnf")
	f.Exec.OnPath(ctl.p.mysqldSafeBin, func(*sys.Cmd) (sys.Result, error) {
		addDB(ctl, f, dbPID)
		f.FS.Put(ctl.p.appserverDBPidFile, []byte("500\n"), 0o644)

		return sys.Result{}, nil
	})
	ctl.withBlockingStart()

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))

	assert.Equal(t, 1, mysqldSafeStarts(ctl, f))
}

func TestSpawnMysqldSafe_ReturnsOncePidFileIsLive(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	f.Exec.OnPath(ctl.p.mysqldSafeBin, func(*sys.Cmd) (sys.Result, error) {
		addDB(ctl, f, dbPID)
		f.FS.Put(ctl.p.appserverDBPidFile, []byte("500\n"), 0o644)

		return sys.Result{}, nil
	})
	ctl.withBlockingStart()

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))
}

func TestSpawnMysqldSafe_WrapperExitBeforeServerFails(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	f.Exec.OnPath(ctl.p.mysqldSafeBin, systest.Fail(1, ""))

	err := ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "mysqld_safe exited before the server started")
}

func TestSpawnMysqldSafe_SlowServerIsBoundedNotFatal(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	ctl.withBlockingStart()
	pumpClock(t, f.Clock, time.Second)

	start := f.Clock.Now()

	require.NoError(t, ctl.spawnMysqldSafe(context.Background(), svcAppserverDB, mycnf, "", ctl.p.appserverDBPidFile))

	elapsed := f.Clock.Now().Sub(start)
	assert.GreaterOrEqual(t, elapsed, mysqldStartTimeout)
	assert.Less(t, elapsed, mysqldStartTimeout+5*time.Second)
}

// The store composite starts appserver-db, then mailbox, which wants
// appserver-db again while mariadbd has not written its pidfile yet: exactly
// one mysqld_safe must be spawned.
func TestServiceStart_StoreSpawnsMysqldSafeOnce(t *testing.T) {
	t.Parallel()

	ctl, f, mycnf := mysqldSafeController(t)
	f.FS.Put(ctl.p.common+"/lib/jvm/java/bin/java", []byte("x"), 0o755)
	f.Exec.OnPath(ctl.p.mysqldSafeBin, func(*sys.Cmd) (sys.Result, error) {
		addMysqldSafe(ctl, f, 400, mycnf)

		return sys.Result{}, nil
	})
	ctl.withBlockingStart()
	pumpClock(t, f.Clock, time.Second)

	require.NoError(t, ctl.ServiceStart(WithNoRewriteContext(context.Background()), svcStore))

	assert.Equal(t, 1, mysqldSafeStarts(ctl, f))
}

// deadlineExec records, for every mysql client call, how long its context
// had left (or -1 without a deadline).
type deadlineExec struct {
	sys.Exec

	path string
	mu   sync.Mutex
	left []time.Duration
}

func (d *deadlineExec) Run(ctx context.Context, c *sys.Cmd) (sys.Result, error) {
	if c.Path == d.path {
		left := time.Duration(-1)
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}

		d.mu.Lock()
		d.left = append(d.left, left)
		d.mu.Unlock()
	}

	return d.Exec.Run(ctx, c)
}

func TestFlushDirtyPages_EveryQueryIsBounded(t *testing.T) {
	t.Parallel()

	ctl, f := flushController(t)
	addDB(ctl, f, dbPID)

	m := &mysqlRecorder{engines: enginesEnabled, status: func(int) string { return "Modified db pages  0\n" }}
	m.install(ctl, f)

	rec := &deadlineExec{Exec: ctl.env.Exec, path: ctl.p.bin + "/mysql"}
	ctl.env.Exec = rec

	ctl.flushAppserverDBDirtyPages(context.Background())

	require.Len(t, rec.left, 3, "show engines, set global, one status poll")

	for _, left := range rec.left {
		assert.Positive(t, left, "the caller's context has no deadline; the query must get one")
		assert.LessOrEqual(t, left, mysqlQueryTimeout)
	}
}

func TestFlushDirtyPages_UnreachableServerSkipsFlush(t *testing.T) {
	t.Parallel()

	ctl, f := flushController(t)
	addDB(ctl, f, dbPID)
	f.Exec.OnPath(ctl.p.bin+"/mysql", systest.Fail(1, "timeout"))

	ctl.flushAppserverDBDirtyPages(context.Background())

	n := 0

	for _, l := range f.Exec.Lines() {
		if strings.HasPrefix(l, ctl.p.bin+"/mysql ") {
			n++
		}
	}

	assert.Equal(t, 1, n, "no further queries once show engines fails")
}
