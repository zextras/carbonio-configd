// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package restart_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/plan"
	"github.com/zextras/carbonio-configd/internal/restart"
	"github.com/zextras/carbonio-configd/internal/services"
)

type applied struct {
	service string
	action  plan.Action
}

// fakeSystemd records the actions the policy carries out on a systemd host.
type fakeSystemd struct {
	systemd bool
	calls   []applied
	reloads [][]string
	err     map[string]error
	// batchErr is added to the error of TryReloadOrRestart, as the failures
	// of its systemctl calls are.
	batchErr error
}

func (f *fakeSystemd) IsSystemdMode() bool { return f.systemd }

func (f *fakeSystemd) TryReloadOrRestart(_ context.Context, services ...string) error {
	f.reloads = append(f.reloads, services)

	var errs []error

	for _, service := range services {
		f.calls = append(f.calls, applied{service, plan.ActionRestart})
		errs = append(errs, f.err[service])
	}

	return errors.Join(append(errs, f.batchErr)...)
}

func (f *fakeSystemd) ApplySystemd(_ context.Context, service string, action plan.Action) error {
	f.calls = append(f.calls, applied{service, action})

	return f.err[service]
}

func newSystemdHarness(systemd bool) (*harness, *fakeSystemd) {
	h := newHarness()
	sd := &fakeSystemd{systemd: systemd, err: map[string]error{}}
	h.policy.WithSystemd(sd)

	return h, sd
}

func logCtx(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()

	var logs bytes.Buffer

	ctx := logger.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))

	return ctx, &logs
}

func TestApply_Systemd_HeavyServicesAreOnlyFlagged(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	ctx, logs := logCtx(t)

	reason := plan.Reason{Kind: plan.ReasonVarChanged, Section: "mailbox", Type: "VAR", Key: "zimbraX", Old: "a", New: "b"}
	pl := &plan.Plan{Restarts: []plan.Restart{
		{Service: "ldap", Action: plan.ActionRestart, Reasons: []plan.Reason{reason}},
		{Service: "mailboxd", Action: plan.ActionRestart, Reasons: []plan.Reason{reason}},
		{Service: "appserver-db", Action: plan.ActionPendingRestart, Reasons: []plan.Reason{reason}},
		{Service: "store", Action: plan.ActionRestart, Reasons: []plan.Reason{reason}},
	}}

	carry := h.policy.Apply(ctx, pl, restart.Settings{Enabled: true})

	assert.Empty(t, carry, "a flagged restart is consumed, not carried")
	assert.Empty(t, sd.calls, "heavy services are never acted on")
	assert.Empty(t, h.queued, "heavy services never reach the restart queue")

	out := logs.String()
	for _, svc := range []string{"ldap", "mailboxd", "appserver-db", "store"} {
		assert.Equal(t, 1, strings.Count(out, "service="+svc+" "), "one INFO line for %s:\n%s", svc, out)
	}

	assert.Equal(t, 4, strings.Count(out, "level=INFO msg=\"Restart pending"))
	assert.Contains(t, out, "section mailbox changed because VAR zimbraX changed 'a'->'b'", "reasons are logged")
}

func TestApply_Systemd_LightServicesTryReloadOrRestart(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	pl := &plan.Plan{Restarts: []plan.Restart{
		req("amavis", enabledReason("amavis")),
		{Service: "memcached", Action: plan.ActionStart},
		{Service: "stats", Action: plan.ActionStop},
		req("ldap"),
	}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: true})

	assert.Empty(t, carry)
	assert.Equal(t, []applied{
		{"amavis", plan.ActionRestart},
		{"memcached", plan.ActionStart},
		{"stats", plan.ActionStop},
	}, sd.calls)
	assert.Empty(t, h.queued, "systemd mode does not use the restart queue")
	assert.Equal(t, 1, h.process, "the manager is still drained once per cycle")
}

// TestApply_Systemd_RestartsGoFirstInOneCall pins CO-4987: the restarts of a
// cycle are handed over together (one systemctl call, each unit once) before
// the starts and stops, so a unit shared by several services is reloaded once.
func TestApply_Systemd_RestartsGoFirstInOneCall(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	pl := &plan.Plan{Restarts: []plan.Restart{
		{Service: "amavis", Action: plan.ActionStart},
		req("antispam"),
		req("antivirus"),
		req("ldap"),
		req("mta"),
	}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: true})

	assert.Empty(t, carry)
	assert.Equal(t, [][]string{{"antispam", "antivirus", "mta"}}, sd.reloads, "one call, heavy services left out")
	assert.Equal(t, applied{"amavis", plan.ActionStart}, sd.calls[len(sd.calls)-1], "starts and stops follow")
}

// TestApply_Systemd_FailedCallIsRetriedAsAWhole: every service a failed call
// reports (all of the call when systemctl names no unit) is carried, while
// starts and stops keep their own outcome.
func TestApply_Systemd_FailedCallIsRetriedAsAWhole(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	sd.batchErr = &services.SystemctlCallError{
		Services: []string{"amavis", "antispam"},
		Err:      errors.New("Unit carbonio-antispam.service not found"),
	}

	stop := plan.Restart{Service: "stats", Action: plan.ActionStop}
	pl := &plan.Plan{Restarts: []plan.Restart{req("amavis"), req("antispam"), stop}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: true})

	assert.Equal(t, []plan.Restart{req("amavis"), req("antispam")}, carry)
}

// TestApply_Systemd_UnresolvedServiceFailsAlone: a service configd cannot map
// to units fails on its own, and the reload of the others in the same call
// stands.
func TestApply_Systemd_UnresolvedServiceFailsAlone(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	sd.err["bogus"] = &services.UnresolvedServiceError{Service: "bogus", Err: errors.New("unknown service: bogus")}

	pl := &plan.Plan{Restarts: []plan.Restart{req("mta"), req("bogus")}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: true})

	assert.Equal(t, [][]string{{"mta", "bogus"}}, sd.reloads)
	assert.Equal(t, []plan.Restart{req("bogus")}, carry, "only the unresolved service is retried")
}

// TestApply_Systemd_PartialFailureRetriesOnlyThatCall pins CO-5019: the
// restarts go to two systemctl calls (try-reload-or-restart, and try-restart
// for clamd), and a failed call holds back only its own services. A failed
// reload must not restart clamd again (signatures reloaded, scanning down
// meanwhile), and a failed clamd restart must not HUP mailthreat again
// (CO-4987).
func TestApply_Systemd_PartialFailureRetriesOnlyThatCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		failed []string
	}{
		{"reload call fails", []string{"amavis", "mta"}},
		{"try-restart call fails", []string{"clamd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, sd := newSystemdHarness(true)
			sd.batchErr = &services.SystemctlCallError{Services: tc.failed, Err: errors.New("Job failed")}

			carry := h.policy.Apply(t.Context(),
				&plan.Plan{Restarts: []plan.Restart{req("amavis"), req("clamd"), req("mta")}},
				restart.Settings{Enabled: true})

			var want []plan.Restart
			for _, s := range tc.failed {
				want = append(want, req(s))
			}

			assert.Equal(t, want, carry)
		})
	}
}

// TestApply_Systemd_UnresolvedAndCallFailure: a joined error holding an
// unresolved service and a failed call retries the unresolved service and the
// services of the failed call, and nothing else.
func TestApply_Systemd_UnresolvedAndCallFailure(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	sd.batchErr = errors.Join(
		&services.UnresolvedServiceError{Service: "bogus", Err: errors.New("unknown service: bogus")},
		&services.SystemctlCallError{Services: []string{"MTA"}, Err: errors.New("Job failed")},
	)

	carry := h.policy.Apply(t.Context(),
		&plan.Plan{Restarts: []plan.Restart{req("mta"), req("bogus"), req("clamd")}},
		restart.Settings{Enabled: true})

	assert.Equal(t, []plan.Restart{req("mta"), req("bogus")}, carry)
}

// TestApply_Systemd_DebouncedAndPlanRestartsShareTheCall covers a debounce
// switched off between cycles: the held-back requests go out in the same call
// as the cycle's own restarts.
func TestApply_Systemd_DebouncedAndPlanRestartsShareTheCall(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)

	h.policy.Apply(t.Context(), &plan.Plan{Restarts: []plan.Restart{req("antivirus")}},
		restart.Settings{Enabled: true, Debounce: debounce})
	require.Empty(t, sd.reloads)

	h.policy.Apply(t.Context(), &plan.Plan{Restarts: []plan.Restart{req("amavis")}}, restart.Settings{Enabled: true})

	assert.Equal(t, [][]string{{"antivirus", "amavis"}}, sd.reloads)

	h.policy.Apply(t.Context(), &plan.Plan{}, restart.Settings{Enabled: true})
	assert.Len(t, sd.reloads, 1, "the debounced request was consumed")
}

func TestApply_Systemd_DisabledCarriesEverythingIncludingPending(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	pl := &plan.Plan{Restarts: []plan.Restart{
		req("mta"),
		{Service: "ldap", Action: plan.ActionPendingRestart},
	}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: false})

	assert.Equal(t, pl.Restarts, carry)
	assert.Empty(t, sd.calls)
	assert.Zero(t, h.process)
}

func TestApply_NotSystemdHostKeepsLegacyRestartsForEverything(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(false)
	pl := &plan.Plan{Restarts: []plan.Restart{
		req("ldap", enabledReason("ldap")),
		req("mailbox", enabledReason("mailbox")),
		req("mta", enabledReason("mta")),
	}}

	carry := h.policy.Apply(t.Context(), pl, restart.Settings{Enabled: true})

	assert.Empty(t, carry)
	assert.Empty(t, sd.calls)
	assert.Equal(t, []string{"add:ldap", "add:mailbox", "add:mta", "process"}, h.callList,
		"legacy hosts restart heavy services too (mta restart=reload happens in the manager)")
}

func TestApply_NoSystemdWiringIsLegacy(t *testing.T) {
	t.Parallel()

	h := newHarness()

	carry := h.policy.Apply(t.Context(), &plan.Plan{Restarts: []plan.Restart{req("ldap")}}, restart.Settings{Enabled: true})

	assert.Empty(t, carry)
	assert.Equal(t, []string{"add:ldap", "process"}, h.callList)
}

func TestApply_Systemd_FailureIsRetriedThenDropped(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	sd.err["proxy"] = errors.New("unit failed")
	ctx, logs := logCtx(t)

	proxy, stats := req("proxy", enabledReason("proxy")), plan.Restart{Service: "stats", Action: plan.ActionStop}
	pl := &plan.Plan{Restarts: []plan.Restart{stats, proxy}}

	// Attempts 1 and 2 are carried; the healthy action is not affected.
	carry := h.policy.Apply(ctx, pl, restart.Settings{Enabled: true})
	assert.Equal(t, []plan.Restart{proxy}, carry)

	carry = h.policy.Apply(ctx, &plan.Plan{Restarts: carry}, restart.Settings{Enabled: true})
	assert.Equal(t, []plan.Restart{proxy}, carry)
	assert.NotContains(t, logs.String(), "level=ERROR")

	// The third failure gives up.
	carry = h.policy.Apply(ctx, &plan.Plan{Restarts: carry}, restart.Settings{Enabled: true})
	assert.Empty(t, carry)
	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), "Giving up")

	// A later success starts from a clean slate.
	sd.err["proxy"] = nil
	carry = h.policy.Apply(ctx, &plan.Plan{Restarts: []plan.Restart{proxy}}, restart.Settings{Enabled: true})
	assert.Empty(t, carry)
}

func TestApply_Systemd_ShutdownIsNotAFailure(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	sd.err["proxy"] = context.Canceled

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	carry := h.policy.Apply(ctx, &plan.Plan{Restarts: []plan.Restart{req("proxy")}}, restart.Settings{Enabled: true})

	assert.Empty(t, carry)
}

func TestApply_Systemd_DebouncedRestartsFollowTheSameRules(t *testing.T) {
	t.Parallel()

	h, sd := newSystemdHarness(true)
	ctx, logs := logCtx(t)
	pl := &plan.Plan{Restarts: []plan.Restart{req("proxy"), req("ldap")}}
	s := restart.Settings{Enabled: true, Debounce: debounce}

	h.policy.Apply(ctx, pl, s)
	assert.Empty(t, sd.calls, "nothing before the quiet period")
	assert.NotContains(t, logs.String(), "Restart pending")

	h.clock.Advance(debounce)
	h.policy.Apply(ctx, &plan.Plan{}, s)

	require.Equal(t, []applied{{"proxy", plan.ActionRestart}}, sd.calls)
	assert.Equal(t, 1, strings.Count(logs.String(), "Restart pending"))

	// Both were consumed: nothing fires again.
	h.clock.Advance(debounce)
	h.policy.Apply(ctx, &plan.Plan{}, s)
	assert.Len(t, sd.calls, 1)
	assert.Equal(t, 1, strings.Count(logs.String(), "Restart pending"))
}
