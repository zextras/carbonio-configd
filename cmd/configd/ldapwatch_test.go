// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

// Tests for the LDAP change trigger glue: with zmconfigd_ldap_change_trigger=FALSE
// no goroutine exists at all, the watcher starts and stops with the key, and it
// wakes the main loop through the same reload channel SIGHUP uses.
package main

import (
	"context"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zextras/carbonio-configd/internal/ldapwatch"
	"github.com/zextras/carbonio-configd/internal/sys/systest"
)

// watchSource is a ldapwatch.Source whose fingerprint the test controls.
type watchSource struct {
	mu    sync.Mutex
	fp    ldapwatch.Fingerprint
	calls int
}

func (s *watchSource) Fingerprint(context.Context) (ldapwatch.Fingerprint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls++

	return s.fp, nil
}

func (s *watchSource) set(fp ldapwatch.Fingerprint) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.fp = fp
}

func (s *watchSource) polls() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.calls
}

// newWatchFixture is the loop fixture on a manual clock with an injected
// source and the watcher key off (a test turns it on), with 5s polls and no
// debounce. The key is on by default in production, see internal/config.
func newWatchFixture(t *testing.T) (*daemonLoopDeps, *systest.Clock, *watchSource) {
	t.Helper()

	deps := newLoopFixture(t)
	fakes := systest.New()
	src := &watchSource{fp: ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g0"}}

	deps.env = fakes.System()
	deps.ldapSource = src
	deps.cfg.LdapChangeTrigger = false
	deps.cfg.LdapChangePollSeconds = 5
	deps.cfg.LdapChangeDebounceSeconds = 0

	return deps, fakes.Clock, src
}

// watcherGoroutines reports whether any goroutine runs LDAP watcher code:
// the watcher itself, its source, or the glue that owns them.
func watcherGoroutines(t *testing.T) bool {
	t.Helper()

	var sb strings.Builder

	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&sb, 1))

	dump := sb.String()

	return strings.Contains(dump, "internal/ldapwatch.") || strings.Contains(dump, "main.startLDAPWatch")
}

func requireNoWatcherGoroutines(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool { return !watcherGoroutines(t) },
		5*time.Second, 5*time.Millisecond, "an LDAP watcher goroutine is running")
}

func waitForWaiters(t *testing.T, clock *systest.Clock, n int) {
	t.Helper()

	require.Eventually(t, func() bool { return clock.Waiters() == n }, 5*time.Second, time.Millisecond)
}

// The opt-out: with zmconfigd_ldap_change_trigger=FALSE nothing is started,
// whatever the iteration count.
func TestSyncLDAPWatch_OffStartsNoWatcherAtAll(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	ctx := context.Background()

	require.False(t, deps.cfg.LdapChangeTrigger)
	requireNoWatcherGoroutines(t) // let goroutines of earlier tests finish exiting

	var w *ldapWatch
	for range 3 {
		w = syncLDAPWatch(ctx, deps, w)
	}

	assert.Nil(t, w, "no handle: nothing was started")
	assert.Zero(t, clock.Waiters(), "nothing is waiting on the clock")
	assert.Zero(t, src.polls(), "the directory is never polled")
	assert.False(t, watcherGoroutines(t), "no watcher goroutine exists")
}

func TestSyncLDAPWatch_SingleRunNeverStartsAWatcher(t *testing.T) {
	deps, _, src := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true
	deps.args.Once = true
	requireNoWatcherGoroutines(t)

	assert.Nil(t, syncLDAPWatch(context.Background(), deps, nil))
	assert.Zero(t, src.polls())
	assert.False(t, watcherGoroutines(t))
}

func TestSyncLDAPWatch_WithoutLDAPClientStartsNothingAndWarnsOnce(t *testing.T) {
	deps, clock, _ := newWatchFixture(t)
	deps.ldapSource = nil // the fixture's config manager has no native LDAP client
	deps.cfg.LdapChangeTrigger = true
	requireNoWatcherGoroutines(t)

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w, "a never-started handle is returned so the warning is not repeated every cycle")
	assert.Same(t, w, syncLDAPWatch(context.Background(), deps, w))
	assert.Zero(t, clock.Waiters())
	assert.False(t, watcherGoroutines(t))

	w.stop() // must be a no-op
}

// A watcher that could not start for lack of an LDAP client starts on the
// first cycle after the client becomes available.
func TestSyncLDAPWatch_StartsOnceTheLDAPClientAppears(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.ldapSource = nil
	deps.cfg.LdapChangeTrigger = true
	requireNoWatcherGoroutines(t)

	idle := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, idle)

	deps.ldapSource = src
	w := syncLDAPWatch(context.Background(), deps, idle)
	require.NotSame(t, idle, w, "the never-started handle is replaced by a running watcher")
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)
	assert.True(t, watcherGoroutines(t))
	assert.Same(t, w, syncLDAPWatch(context.Background(), deps, w), "a running watcher is not restarted")
}

func TestSyncLDAPWatch_FollowsTheKey(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	ctx := context.Background()

	deps.cfg.LdapChangeTrigger = true
	w := syncLDAPWatch(ctx, deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1) // baseline taken, parked on the injected clock
	assert.Equal(t, 1, src.polls())
	assert.True(t, watcherGoroutines(t))
	assert.Same(t, w, syncLDAPWatch(ctx, deps, w), "a running watcher is not restarted every cycle")

	deps.cfg.LdapChangeTrigger = false
	assert.Nil(t, syncLDAPWatch(ctx, deps, w), "turning the key off stops the watcher")
	requireNoWatcherGoroutines(t)
	assert.Zero(t, clock.Waiters())

	// And on again: a fresh watcher with a fresh baseline.
	deps.cfg.LdapChangeTrigger = true
	w = syncLDAPWatch(ctx, deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)
	waitForWaiters(t, clock, 1)
	assert.Equal(t, 2, src.polls())
}

func TestSyncLDAPWatch_NoChangeNoReload(t *testing.T) {
	deps, clock, _ := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)

	for range 3 {
		clock.Advance(5 * time.Second)
		waitForWaiters(t, clock, 1)
	}

	assert.Empty(t, deps.reloadChan, "an unchanged directory never wakes the main loop")
}

// A change wakes a main loop that is sleeping out its 300s interval, using the
// very channel SIGHUP and REWRITE use, long before the interval elapses.
func TestLDAPChangeWakesTheSleepingMainLoop(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true
	ctx := context.Background()

	w := syncLDAPWatch(ctx, deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)

	slept := make(chan bool, 1)

	go func() { slept <- SleepWithContext(ctx, deps.env.Clock, 300*time.Second, deps.reloadChan) }()

	waitForWaiters(t, clock, 2) // the watcher's poll wait and the loop's interval timer

	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1"})
	clock.Advance(5 * time.Second)

	select {
	case interrupted := <-slept:
		assert.True(t, interrupted, "the sleep was cut short by the change, not by the interval")
	case <-time.After(5 * time.Second):
		t.Fatal("an LDAP change did not wake the sleeping main loop")
	}
}

// The token an LDAP change leaves is consumed like a SIGHUP one: the next
// iteration sees reloadSignaled, so it is never skipped as an idle poll and
// runs the full cycle.
func TestLDAPChangeRunsAFullCycle(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)
	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentServers: "s1", ldapwatch.ComponentGlobal: "g0"})
	clock.Advance(5 * time.Second)
	waitForWaiters(t, clock, 1)

	require.Len(t, deps.reloadChan, 1, "one token for the change")

	before := deps.trigger.EventCounter.Load()
	st := &loopIterState{}

	assert.Equal(t, iterContinue, consumeReloadSignal(context.Background(), deps.reloadChan, st))
	assert.True(t, st.reloadSignaled)
	assert.Equal(t, before, deps.trigger.EventCounter.Load(), "no requested sections: a plain cycle")
	assert.Empty(t, deps.appState.TakeRequestedConfigs(),
		"no section is requested, so the planner treats the cycle as non-REWRITE and releases deferred restarts")

	deps.cfg.SkipIdlePolls = true
	deps.appState.FirstRun = false
	assert.False(t, isIdlePoll(deps.cfg, deps.appState, deps.trigger, before, st.reloadSignaled),
		"even with zmconfigd_skip_idle_polls the cycle runs")
}

// A burst of writes leaves at most one token: the channel holds one and the
// watcher coalesces what it sees into one trigger anyway.
func TestLDAPChangeBurstLeavesOneToken(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true
	deps.cfg.LdapChangeDebounceSeconds = 2

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)
	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1"})
	clock.Advance(5 * time.Second)
	waitForWaiters(t, clock, 1)
	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g2"})
	clock.Advance(2 * time.Second)
	waitForWaiters(t, clock, 1)

	assert.Empty(t, deps.reloadChan, "still inside the quiet window")

	clock.Advance(2 * time.Second)
	waitForWaiters(t, clock, 1)

	assert.Len(t, deps.reloadChan, 1)
}

func TestLDAPWatchStopsWhenTheDaemonContextIsCancelled(t *testing.T) {
	deps, clock, _ := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true

	ctx, cancel := context.WithCancel(context.Background())

	w := syncLDAPWatch(ctx, deps, nil)
	require.NotNil(t, w)

	waitForWaiters(t, clock, 1)
	require.True(t, watcherGoroutines(t), "the scan must see a live watcher, or it proves nothing")

	cancel()

	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher outlived the daemon context")
	}

	requireNoWatcherGoroutines(t)
	w.stop() // joining an already stopped watcher returns at once
}

func TestMainLoopActionTrigger_TriggerReloadDoesNotBlock(t *testing.T) {
	tr := &MainLoopActionTrigger{ReloadChan: make(chan struct{}, 1)}

	assert.True(t, tr.TriggerReload(context.Background(), "first"))
	assert.False(t, tr.TriggerReload(context.Background(), "second, channel full"))

	assert.Len(t, tr.ReloadChan, 1)
}

// The metrics tell a change that woke the loop from one a queued wake-up
// already covered, and count failed polls.
func TestLDAPChangeMetrics(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.cfg.LdapChangeTrigger = true

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1)
	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1"})
	clock.Advance(5 * time.Second)
	waitForWaiters(t, clock, 1)

	// The token is not consumed: the next change finds the loop already woken.
	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1", ldapwatch.ComponentDomains: "d1"})
	clock.Advance(5 * time.Second)
	waitForWaiters(t, clock, 1)

	out := string(deps.configManager.Metrics().Render())
	assert.Contains(t, out, `configd_ldap_change_triggers_total{component="global",result="cycle_requested"} 1`)
	assert.Contains(t, out, `configd_ldap_change_triggers_total{component="domains",result="already_pending"} 1`)
	assert.NotContains(t, out, "configd_ldap_watch_poll_failures_total")
}

// fakeSubscriber is a content-sync stream the test drives: Subscribe reports the
// stream live at once and then blocks until its context is done; notify plays a
// change.
type fakeSubscriber struct {
	mu      sync.Mutex
	changed func()
	started chan struct{}
}

func newFakeSubscriber() *fakeSubscriber { return &fakeSubscriber{started: make(chan struct{}, 8)} }

func (f *fakeSubscriber) Subscribe(ctx context.Context, live, changed func()) error {
	f.mu.Lock()
	f.changed = changed
	f.mu.Unlock()

	live()

	f.started <- struct{}{}

	<-ctx.Done()

	return ctx.Err() //nolint:wrapcheck // the watcher wants the bare context error
}

func (f *fakeSubscriber) notify() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.changed()
}

// With a stream the glue wakes the main loop from a notification, not from the
// poll interval: the clock only moves by the debounce window, which is shorter
// than a poll.
func TestLDAPWatchSyncStreamWakesTheMainLoop(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	sub := newFakeSubscriber()
	deps.ldapSubscriber = sub
	deps.cfg.LdapChangeTrigger = true
	deps.cfg.LdapChangeDebounceSeconds = 2

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	<-sub.started
	waitForWaiters(t, clock, 1) // the resync timer: no poll is armed in sync mode
	require.Equal(t, 1, src.polls(), "the catch-up read is the baseline")
	assert.Contains(t, string(deps.configManager.Metrics().Render()), `configd_ldap_watch_mode{mode="sync"} 1`)

	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1"})
	sub.notify()
	waitForWaiters(t, clock, 2) // resync timer and the quiet window

	assert.Empty(t, deps.reloadChan)

	clock.Advance(2 * time.Second)
	require.Eventually(t, func() bool { return len(deps.reloadChan) == 1 }, 5*time.Second, time.Millisecond,
		"one cycle for the change")
	assert.Equal(t, 2, src.polls(), "one fingerprint read for the notification")
	// The trigger counts the change after it queues the reload: wait for it.
	require.Eventually(t, func() bool {
		return strings.Contains(string(deps.configManager.Metrics().Render()),
			`configd_ldap_change_triggers_total{component="global",result="cycle_requested"} 1`)
	}, 5*time.Second, time.Millisecond, "the change is counted")
}

// A subscriber that reports the directory cannot stream leaves the watcher
// polling, and the glue says so in the mode gauge.
func TestLDAPWatchUnsupportedSyncPolls(t *testing.T) {
	deps, clock, src := newWatchFixture(t)
	deps.ldapSubscriber = unsupportedSubscriber{}
	deps.cfg.LdapChangeTrigger = true

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)
	t.Cleanup(w.stop)

	waitForWaiters(t, clock, 1) // the poll wait
	assert.Equal(t, 1, src.polls())

	src.set(ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g1"})
	clock.Advance(5 * time.Second)
	waitForWaiters(t, clock, 1)

	assert.Len(t, deps.reloadChan, 1)
	assert.Contains(t, string(deps.configManager.Metrics().Render()), `configd_ldap_watch_mode{mode="poll"} 1`)
}

type unsupportedSubscriber struct{}

func (unsupportedSubscriber) Subscribe(context.Context, func(), func()) error {
	return ldapwatch.ErrSyncUnsupported
}

// panicOnceSource panics on its first fingerprint read, which kills the watcher
// goroutine (the panic is recovered), then behaves like watchSource.
type panicOnceSource struct {
	watchSource

	panicked atomic.Bool
}

func (s *panicOnceSource) Fingerprint(ctx context.Context) (ldapwatch.Fingerprint, error) {
	if s.panicked.CompareAndSwap(false, true) {
		panic("boom")
	}

	return s.watchSource.Fingerprint(ctx)
}

// A watcher whose goroutine died of a panic is started again by the next
// cycle, instead of leaving change detection off until a restart.
func TestSyncLDAPWatch_RestartsAWatcherThatPanicked(t *testing.T) {
	deps, clock, _ := newWatchFixture(t)
	src := &panicOnceSource{watchSource: watchSource{fp: ldapwatch.Fingerprint{ldapwatch.ComponentGlobal: "g0"}}}
	deps.ldapSource = src
	deps.cfg.LdapChangeTrigger = true

	w := syncLDAPWatch(context.Background(), deps, nil)
	require.NotNil(t, w)

	require.Eventually(t, w.ended, 5*time.Second, time.Millisecond, "the panic ends the watcher goroutine")

	restarted := syncLDAPWatch(context.Background(), deps, w)
	require.NotSame(t, w, restarted)
	t.Cleanup(restarted.stop)

	waitForWaiters(t, clock, 1)
	assert.False(t, restarted.ended())
	assert.Equal(t, 1, src.polls(), "the restarted watcher took its baseline")
}
