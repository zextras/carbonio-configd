// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package services

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zextras/carbonio-configd/internal/config"
	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/sys"
)

// mysqlShutdownTimeoutKey is the localconfig key (seconds) bounding the wait
// for a mariadbd to exit after SIGTERM, shared by every MysqldSpec service.
const mysqlShutdownTimeoutKey = "zimbra_mysql_shutdown_timeout"

// startMysqld spawns mysqld_safe for a MysqldSpec service (legacy
// mysql.server start through a direct exec, so the daemon has no runtime
// dependency on the legacy shell wrapper). The store composite starts
// appserver-db before the JVM so mailboxd finds port 7306 ready. A spec with
// Active set starts only on hosts where it reports true; one with
// OptionalDefaults skips quietly when its defaults file is not configured.
func (c *Controller) startMysqld(ctx context.Context, def *ServiceDef) error {
	spec := def.Mysqld

	if spec.Active != nil && !spec.Active(ctx) {
		return nil
	}

	lc, err := c.loadConfig()
	if err != nil {
		return fmt.Errorf("load localconfig: %w", err)
	}

	defaults := lc[spec.DefaultsKey]
	if defaults == "" && spec.OptionalDefaults {
		logger.InfoContext(ctx, spec.DefaultsKey+" not set; skipping "+def.Name+" start")

		return nil
	}

	return c.spawnMysqldSafe(ctx, def.Name, defaults, lc[spec.ErrlogKey], def.PidFile)
}

// stopMysqldService is the legacy-mode stop of a MysqldSpec service: a clean,
// never-killed shutdown (appserver-db's InnoDB flush ran as a PreStop hook).
func (c *Controller) stopMysqldService(ctx context.Context, def *ServiceDef) error {
	if def.Mysqld.Active != nil && !def.Mysqld.Active(ctx) {
		return nil
	}

	return c.stopMysqld(ctx, def)
}

// antispamDBEnabled gates the antispam lifecycle hooks. Mirrors the guard at
// the top of legacy antispam-mysql.server: run the DB locally only when
// antispam_mysql_enabled is truthy AND antispam_mysql_host resolves to this
// host. Elsewhere the DB is managed by another node and our hook is a no-op.
func (c *Controller) antispamDBEnabled(ctx context.Context) bool {
	lc, err := c.loadConfig()
	if err != nil {
		return false
	}

	if !config.IsTruthy(lc["antispam_mysql_enabled"]) {
		return false
	}

	host := strings.TrimSpace(lc["antispam_mysql_host"])
	if host == "" {
		return false
	}

	if host == loopbackIPv4 || host == localhostName {
		return true
	}

	out, err := sys.Output(ctx, c.env.Exec, c.p.bin+"/zmhostname")
	if err != nil {
		return false
	}

	return host == strings.TrimSpace(string(out))
}

// spawnMysqldSafe starts a detached mysqld_safe wrapper that in turn forks
// mariadbd with the flags read from defaultsFile. Matches the invocation
// observed in production containers:
//
//	mysqld_safe --defaults-file=... --external-locking
//	            --log-error=... --malloc-lib=... --ledir=...
//
// Returns nil (skip) when the pidfile already points at a live process —
// idempotent start behavior matching mysql.server's check_running. A
// mysqld_safe of the same defaults file that is already alive is waited for
// instead (see awaitRunningMysqldSafe): mariadbd writes the pidfile only once
// its engines are up, so without that check a second start in that window
// (store starting appserver-db and then mailbox wanting it) spawned a second
// mysqld_safe on the same datadir. After the spawn it waits for the pidfile
// like legacy mysql.server start waited for the server (see
// awaitMysqldPidFile).
func (c *Controller) spawnMysqldSafe(ctx context.Context, name, defaultsFile, errlogFile, pidfile string) error {
	if defaultsFile == "" {
		return fmt.Errorf("%s: defaults file path not set in localconfig", name)
	}

	if running, ok := c.isRunningByPidFile(pidfile); ok && running {
		logger.InfoContext(ctx, "DB already running", "name", name, "pidfile", pidfile)

		return nil
	}

	wrapper := c.p.mysqldSafeBin + " " + defaultsFile

	if pids, err := c.scanProcesses(wrapper); err == nil && len(pids) > 0 {
		logger.InfoContext(ctx, "mysqld_safe already running; waiting for its server", "name", name, "pid", pids[0])

		if spawn, waitErr := c.awaitRunningMysqldSafe(ctx, name, wrapper, pidfile); waitErr != nil || !spawn {
			return waitErr
		}

		logger.InfoContext(ctx, "mysqld_safe exited without a running server; starting a new one", "name", name)
	}

	args := []string{
		"--defaults-file=" + defaultsFile,
		"--external-locking",
	}

	if errlogFile != "" {
		args = append(args, "--log-error="+errlogFile)
	}

	args = append(args,
		"--malloc-lib="+c.p.mysqldMallocLib,
		"--ledir="+c.p.mysqldSafeLedir,
	)

	logFd, err := c.openLogFile(c.p.log + "/mysqld_safe_" + name + ".out")
	if err != nil {
		return fmt.Errorf("%s: open log file: %w", name, err)
	}

	// mysqld_safe must outlive the CLI invocation — see the same pattern in
	// startDetached (cli_process.go). Starting it with ctx would tie the
	// daemon's lifetime to this function's ctx, which is the exact opposite
	// of what we want.
	proc, startErr := c.env.Exec.Start(context.Background(), &sys.Cmd{
		Path:   c.p.mysqldSafeBin,
		Args:   args,
		Stdout: logFd,
		Stderr: logFd,
		Setsid: true,
	})
	if startErr != nil {
		_ = logFd.Close()

		return fmt.Errorf("%s: spawn mysqld_safe: %w", name, startErr)
	}

	_ = logFd.Close()

	logger.InfoContext(ctx, "Spawned mysqld_safe",
		"name", name, "defaults", defaultsFile, "log", c.p.log+"/mysqld_safe_"+name+".out")

	// A goroutine reaps the wrapper and reports its exit, so the wait fails
	// fast when it dies during startup; it owns the handle from here on.
	exited := make(chan error, 1)

	go func() { exited <- proc.Wait() }()

	return c.awaitMysqldPidFile(ctx, name, pidfile, exited)
}

// awaitRunningMysqldSafe waits, for up to mysqldStartTimeout, for the server of
// a mysqld_safe that is already alive, and reports whether a new one must be
// spawned: only when that wrapper exits with no live server, as when a start
// follows a stop while the old wrapper is still in its shutdown tail. A wrapper
// still starting its server when the wait ends is left to it, as in
// awaitMysqldPidFile.
func (c *Controller) awaitRunningMysqldSafe(ctx context.Context, name, wrapper, pidfile string) (bool, error) {
	deadline := c.env.Clock.Now().Add(mysqldStartTimeout)

	for {
		if running, ok := c.isRunningByPidFile(pidfile); ok && running {
			return false, nil
		}

		// A failed scan counts as gone, as at the spawnMysqldSafe check.
		pids, scanErr := c.scanProcesses(wrapper)
		if wrapperAlive := scanErr == nil && len(pids) > 0; !wrapperAlive {
			return true, nil
		}

		if !c.env.Clock.Now().Before(deadline) {
			logger.WarnContext(ctx, "DB not started yet; mysqld_safe keeps starting it",
				"name", name, "pidfile", pidfile, "waited", mysqldStartTimeout)

			return false, nil
		}

		if !c.pause(ctx, mysqlPollInterval) {
			return false, fmt.Errorf("%s: waiting for the running mysqld_safe: %w", name, ctx.Err())
		}
	}
}

// errMysqldSafeExited is a mysqld_safe that exited with status 0 before its
// server wrote the pidfile.
var errMysqldSafeExited = errors.New("exit status 0")

// awaitMysqldPidFile waits, for up to mysqldStartTimeout, until pidfile names
// a live process. A wrapper that exits first fails the start (unless the server
// it raced with is up). A server still starting when the wait ends (InnoDB
// crash recovery) is only logged, as legacy mysql.server printed "failed." and
// exited 0: mysqld_safe keeps it coming up and `control start` verifies it.
func (c *Controller) awaitMysqldPidFile(ctx context.Context, name, pidfile string, exited <-chan error) error {
	deadline := c.env.Clock.Now().Add(mysqldStartTimeout)

	for {
		if running, ok := c.isRunningByPidFile(pidfile); ok && running {
			return nil
		}

		if !c.env.Clock.Now().Before(deadline) {
			logger.WarnContext(ctx, "DB not started yet; mysqld_safe keeps starting it",
				"name", name, "pidfile", pidfile, "waited", mysqldStartTimeout)

			return nil
		}

		select {
		case err := <-exited:
			if running, ok := c.isRunningByPidFile(pidfile); ok && running {
				return nil
			}

			if err == nil {
				err = errMysqldSafeExited
			}

			return fmt.Errorf("%s: mysqld_safe exited before the server started (see %s): %w",
				name, c.p.log+"/mysqld_safe_"+name+".out", err)
		case <-ctx.Done():
			return fmt.Errorf("%s: waiting for the server to start: %w", name, ctx.Err())
		case <-c.env.Clock.After(mysqlPollInterval):
		}
	}
}

// Safe-stop tuning of the mariadb launchers.
const (
	// mysqlShutdownTimeoutDefault is the wait for mariadbd to exit after
	// SIGTERM when zimbra_mysql_shutdown_timeout is unset (the localconfig
	// default is 60).
	mysqlShutdownTimeoutDefault = 60 * time.Second
	// innodbFlushTimeout is how long the pre-stop flush waits for InnoDB to
	// write its dirty pages (legacy storectl.sh: 600 x 1s).
	innodbFlushTimeout = 600 * time.Second
	// mysqlQueryTimeout bounds each mysql client call of the pre-stop flush,
	// so a wedged server cannot hang the stop.
	mysqlQueryTimeout = 30 * time.Second
	// mysqldStartTimeout is how long a start waits for the server's pidfile
	// (legacy mysql.server: 10 x 3s mysqladmin ping).
	mysqldStartTimeout = 30 * time.Second
	mysqlPollInterval  = time.Second
)

// stopMysqld terminates the mariadbd of def: SIGTERM to its pid, then a
// bounded wait for it to exit. It never escalates to SIGKILL — a mariadbd
// killed while flushing needs InnoDB crash recovery at the next start — so a
// server that outlives the wait is reported as an error and left running.
// A server that is not running is a successful stop.
func (c *Controller) stopMysqld(ctx context.Context, def *ServiceDef) error {
	pid := c.runningPID(ctx, def)
	if pid == 0 {
		logger.InfoContext(ctx, "DB already stopped", "name", def.Name)

		_ = c.env.FS.Remove(def.PidFile)

		return nil
	}

	timeout := mysqlShutdownTimeoutDefault

	if lc, err := c.loadConfig(); err == nil {
		if secs, convErr := strconv.Atoi(strings.TrimSpace(lc[mysqlShutdownTimeoutKey])); convErr == nil && secs > 0 {
			timeout = time.Duration(secs) * time.Second
		}
	}

	c.signalPID(pid, syscall.SIGTERM)

	switch c.pollUntilExit(ctx, pid, timeout, mysqlPollInterval) {
	case pollCancelled:
		return fmt.Errorf("%s (pid %d) still running after SIGTERM; wait interrupted: %w", def.Name, pid, ctx.Err())
	case pollTimedOut:
		return fmt.Errorf("%s (pid %d) still running %s after SIGTERM; not forcing termination "+
			"(SIGKILL would require InnoDB crash recovery)", def.Name, pid, timeout)
	case pollExited:
	}

	_ = c.env.FS.Remove(def.PidFile)

	logger.InfoContext(ctx, "DB stopped", "name", def.Name, "pid", pid)

	return nil
}

// appserverDBFlushHook is the PreStop hook of appserver-db: it flushes InnoDB
// before the stop in both orchestration modes.
func (c *Controller) appserverDBFlushHook(ctx context.Context, _ *ServiceManager) error {
	c.flushAppserverDBDirtyPages(ctx)

	return nil
}

// flushAppserverDBDirtyPages makes InnoDB write its buffered pages to disk
// before the server is stopped, like legacy storectl.sh flushDirtyPages:
//
//  1. only when the server runs and InnoDB is not DISABLED;
//  2. set global innodb_max_dirty_pages_pct=0;
//  3. poll `show engine innodb status` until every buffer pool instance reports
//     "Modified db pages 0", for up to innodbFlushTimeout.
//
// Best effort: a failed step is logged and the stop proceeds.
func (c *Controller) flushAppserverDBDirtyPages(ctx context.Context) {
	def := c.registry[svcAppserverDB]
	if def == nil || c.runningPID(ctx, def) == 0 {
		return
	}

	lc, err := c.loadConfig()
	if err != nil {
		logger.WarnContext(ctx, "InnoDB flush skipped: localconfig load failed", "error", err)

		return
	}

	password := lc["zimbra_mysql_password"]
	if password == "" {
		logger.WarnContext(ctx, "InnoDB flush skipped: zimbra_mysql_password is not set")

		return
	}

	query := func(stmt string) (string, error) {
		qctx, cancel := context.WithTimeout(ctx, mysqlQueryTimeout)
		defer cancel()

		// The password travels in MYSQL_PWD, not argv, so it never shows in
		// /proc/<pid>/cmdline.
		res, qErr := c.env.Exec.Run(qctx, &sys.Cmd{
			Path: c.p.bin + "/mysql",
			Args: []string{"-u", "zextras", "-e", stmt},
			Env:  []string{"MYSQL_PWD=" + password},
		})

		return string(res.Stdout), qErr
	}

	engines, qErr := query("show engines;")
	if qErr != nil {
		logger.WarnContext(ctx, "Could not query the server to flush InnoDB; proceeding to stop",
			"error", qErr)

		return
	}

	if innodbDisabled(engines) {
		return
	}

	if _, qErr := query("set global innodb_max_dirty_pages_pct=0;"); qErr != nil {
		logger.WarnContext(ctx, "Could not signal InnoDB to flush dirty pages; proceeding to stop",
			"error", qErr)

		return
	}

	deadline := c.env.Clock.Now().Add(innodbFlushTimeout)

	for c.env.Clock.Now().Before(deadline) {
		status, qErr := query(`show engine innodb status\G`)
		if qErr != nil {
			logger.WarnContext(ctx, "Could not read InnoDB status while flushing; proceeding to stop",
				"error", qErr)

			return
		}

		if modifiedDBPages(status) == 0 {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-c.env.Clock.After(mysqlPollInterval):
		}
	}

	logger.WarnContext(ctx, "InnoDB still has dirty pages after the flush wait; proceeding to stop",
		"timeout", innodbFlushTimeout)
}

// innodbDisabled reports whether `show engines` lists InnoDB as DISABLED.
func innodbDisabled(engines string) bool {
	for line := range strings.SplitSeq(engines, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) > 1 && fields[0] == "InnoDB" {
			return strings.TrimSpace(fields[1]) == "DISABLED"
		}
	}

	return false
}

// modifiedDBPages sums the "Modified db pages N" lines of `show engine innodb
// status\G` (one per buffer pool instance). An output without any such line
// counts as nothing to wait for.
func modifiedDBPages(status string) int {
	total := 0

	for line := range strings.SplitSeq(status, "\n") {
		if !strings.HasPrefix(line, "Modified db pages") {
			continue
		}

		fields := strings.Fields(line)

		if n, err := strconv.Atoi(fields[len(fields)-1]); err == nil {
			total += n
		}
	}

	return total
}
