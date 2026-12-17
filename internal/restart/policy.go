// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

// Package restart is the restart policy of a configd cycle. It consumes the
// service restarts of a plan.Plan and returns the plan entries it did not
// consume so the next cycle carries them.
//
// What "restart" means depends on how the host runs its services:
//
//   - Legacy hosts (no Carbonio systemd target enabled): every entry is handed
//     to the services.Manager with the reasons that caused it, and the manager
//     runs the queue (start order, retries, MTA reload conversion).
//   - Systemd hosts (WithSystemd): a restart of a heavy service (plan.HeavyService:
//     mailbox, appserver-db, store, ldap) is never executed, only flagged
//     "restart pending" with one INFO line carrying the reasons; the other
//     services of a cycle get one "systemctl try-reload-or-restart" on all
//     their units, each unit once. Start and stop entries are carried out as
//     such, after the restarts.
//
// Config-driven restarts never cascade through DEPENDS (legacy zmconfigd
// queues dependents only after a stop or start); only the watchdog does.
//
// Optionally (localconfig zmconfigd_restart_debounce_seconds, off by default)
// requests are coalesced across cycles: a service is acted on only once it has
// been quiet for the debounce period.
package restart

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/metrics"
	"github.com/zextras/carbonio-configd/internal/plan"
	"github.com/zextras/carbonio-configd/internal/services"
	"github.com/zextras/carbonio-configd/internal/sys"
	"github.com/zextras/carbonio-configd/internal/systemd"
)

// maxAttempts is how many cycles a failing restart (the manager refusing it,
// or a failing systemd action) is tried before it is dropped. For systemd it
// mirrors the service manager's MaxFailedRestarts (the units' own Restart=
// handles crashes); the legacy path uses the same cap so a permanently refused
// request does not retry forever.
const maxAttempts = 3

// Systemd is the host side of the systemd mode: whether services are managed
// through units, and how a plan entry is carried out on them. It is satisfied
// by *services.ServiceManager.
type Systemd interface {
	systemd.Mode
	// TryReloadOrRestart carries out the restarts of a cycle: one
	// try-reload-or-restart of the units of all services, each unit once.
	TryReloadOrRestart(ctx context.Context, services ...string) error
	// ApplySystemd carries out a start or stop of service.
	ApplySystemd(ctx context.Context, service string, action plan.Action) error
}

// The config manager finds the systemd side with a type assertion: a
// ServiceManager that stopped satisfying Systemd would silently fall back to
// the legacy restarts.
var _ Systemd = (*services.ServiceManager)(nil)

// request is one restart request a cycle acts on, from the plan or from the
// debounced set.
type request struct {
	service string
	action  plan.Action
	reasons []string
	kinds   []string
}

// Settings are the per-cycle restart settings read from localconfig.
type Settings struct {
	// Enabled is zmconfigd_enable_config_restarts (cfg.RestartConfig). When
	// false the plan restarts are not consumed; they are returned as carry.
	Enabled bool
	// Debounce is zmconfigd_restart_debounce_seconds. 0 disables debouncing:
	// every plan restart is acted on in the cycle it appears in.
	Debounce time.Duration
}

// pendingRestart is a debounced restart request.
type pendingRestart struct {
	action      plan.Action
	reasons     []string
	kinds       []string
	lastRequest time.Time
}

// Policy applies Settings to the restarts of a plan.
//
// A Policy is for the sequential main loop only: it holds the debounce and
// failure state in memory (lost when the process restarts) and is not safe for
// concurrent use.
type Policy struct {
	mgr      services.Manager
	systemd  Systemd
	clock    sys.Clock
	pending  map[string]*pendingRestart
	failures map[string]int
	metrics  *metrics.Registry
}

// New returns a Policy that queues restarts on mgr and reads time from clock.
func New(mgr services.Manager, clock sys.Clock) *Policy {
	return &Policy{
		mgr:      mgr,
		clock:    clock,
		pending:  make(map[string]*pendingRestart),
		failures: make(map[string]int),
	}
}

// WithMetrics makes the policy count the restarts it queues in reg (nil: off)
// and returns the policy.
func (p *Policy) WithMetrics(reg *metrics.Registry) *Policy {
	p.metrics = reg

	return p
}

// WithSystemd lets the policy follow the systemd rules when sd reports a
// systemd host (nil: always the legacy path) and returns the policy.
func (p *Policy) WithSystemd(sd Systemd) *Policy {
	p.systemd = sd

	return p
}

// SystemdMode reports whether this cycle follows the systemd rules: the policy
// holds the one systemd-mode answer of the config manager. A nil policy or one
// without a systemd host is never in systemd mode.
func (p *Policy) SystemdMode() bool {
	return p != nil && systemd.Managed(p.systemd)
}

// Apply runs the restart policy for one cycle and returns the plan restarts
// that were NOT consumed (to be carried into the next cycle's
// plan.Input.Carry.Restarts). Call it every cycle, even when the plan has no
// restarts, so debounced requests fire when they come due.
func (p *Policy) Apply(ctx context.Context, pl *plan.Plan, s Settings) []plan.Restart {
	ctx = logger.ContextWithComponentOnce(ctx, "restart")

	if !s.Enabled {
		return pl.Restarts
	}

	logger.DebugContext(ctx, "Executing service restarts")

	var carry []plan.Restart

	if s.Debounce <= 0 {
		// Anything held back by an earlier debounce setting goes out now,
		// together with this cycle's restarts.
		carry = p.run(ctx, func(*pendingRestart) bool { return true }, pl.Restarts)
	} else {
		now := p.clock.Now()
		p.record(pl.Restarts, now)
		p.run(ctx, func(r *pendingRestart) bool { return now.Sub(r.lastRequest) >= s.Debounce }, nil)
	}

	p.process(ctx)

	logger.DebugContext(ctx, "Service restarts complete")

	return carry
}

// run acts, in one go, on the pending requests accepted by due (in sorted
// service order) and on restarts. A pending request that must be tried again
// stays pending for the next Apply; the restarts that must be tried again are
// returned.
func (p *Policy) run(ctx context.Context, due func(*pendingRestart) bool, restarts []plan.Restart) []plan.Restart {
	names := make([]string, 0, len(p.pending))

	for name, r := range p.pending {
		if due(r) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	reqs := make([]request, 0, len(names)+len(restarts))

	for _, name := range names {
		r := p.pending[name]
		reqs = append(reqs, request{name, r.action, slices.Clone(r.reasons), r.kinds})
	}

	for _, e := range restarts {
		reqs = append(reqs, request{e.Service, e.Action, plan.Strings(e.Reasons), reasonKinds(e.Reasons)})
	}

	retry := p.act(ctx, reqs)

	for i, name := range names {
		if !retry[i] {
			delete(p.pending, name)
		}
	}

	var carry []plan.Restart

	for i, e := range restarts {
		if retry[len(names)+i] {
			carry = append(carry, e)
		}
	}

	return carry
}

// act carries out the requests and reports, for each, whether it must be
// tried again. On a systemd host the restarts go first and together, in one
// TryReloadOrRestart, so a unit shared by several services is reloaded once:
// amavisd (carbonio-mailthreat.service, in amavis, antivirus and antispam)
// dies on a second HUP that arrives while it re-executes after the first
// (CO-4987). The other requests follow one by one, in order.
func (p *Policy) act(ctx context.Context, reqs []request) []bool {
	sd := p.SystemdMode()
	batched := func(r *request) bool {
		return sd && plan.Classify(r.action, r.service, true) == plan.ActionRestart
	}

	var (
		batch []string
		err   error
	)

	for i := range reqs {
		if batched(&reqs[i]) {
			batch = append(batch, reqs[i].service)
		}
	}

	if len(batch) > 0 {
		err = p.systemd.TryReloadOrRestart(ctx, batch...)
	}

	retry := make([]bool, len(reqs))

	for i := range reqs {
		r := &reqs[i]

		switch {
		case batched(r):
			retry[i] = p.settle(ctx, r, errFor(err, r.service))
		case !sd:
			retry[i] = p.queueLegacy(ctx, r)
		case plan.Classify(r.action, r.service, true) == plan.ActionPendingRestart:
			logger.InfoContext(ctx, "Restart pending: service is not restarted automatically, restart it manually",
				"service", r.service, "reasons", r.reasons)
		default:
			retry[i] = p.settle(ctx, r, p.systemd.ApplySystemd(ctx, r.service, r.action))
		}
	}

	return retry
}

// errFor returns the part of err, the error of a shared reload, that concerns
// service: its own *services.UnresolvedServiceError and the failures of the
// systemctl calls (*services.SystemctlCallError) that had its units. A
// service configd cannot map to units ("bogus", say) thus fails alone, and a
// failed call holds back only the services in it, not those of the other call
// (CO-5019). An error that names no service concerns them all.
func errFor(err error, service string) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var mine []error

		for _, e := range joined.Unwrap() {
			mine = append(mine, errFor(e, service))
		}

		return errors.Join(mine...)
	}

	var (
		unresolved *services.UnresolvedServiceError
		call       *services.SystemctlCallError
	)

	switch {
	case errors.As(err, &unresolved):
		if !strings.EqualFold(unresolved.Service, service) {
			return nil
		}
	case errors.As(err, &call):
		if !slices.ContainsFunc(call.Services, func(s string) bool { return strings.EqualFold(s, service) }) {
			return nil
		}
	}

	return err
}

// queueLegacy hands the restart to the manager; it returns true when the
// manager refused it.
func (p *Policy) queueLegacy(ctx context.Context, r *request) (retry bool) {
	if err := p.mgr.AddRestartWithReasons(ctx, r.service, slices.Clone(r.reasons)); err != nil {
		p.failures[r.service]++

		if p.failures[r.service] >= maxAttempts {
			delete(p.failures, r.service)
			logger.ErrorContext(ctx, "Giving up on restart after repeated failures",
				"service", r.service, "attempts", maxAttempts, "error", err)

			return false
		}

		logger.WarnContext(ctx, "Failed to queue restart, will retry next cycle",
			"service", r.service,
			"error", err)

		return true
	}

	delete(p.failures, r.service)
	p.metrics.RestartRequested(r.service, r.kinds)

	return false
}

// settle records the outcome err of a systemd action on r and reports whether
// it must be tried again (it failed and has attempts left).
func (p *Policy) settle(ctx context.Context, r *request, err error) (retry bool) {
	if err == nil {
		delete(p.failures, r.service)
		p.metrics.RestartRequested(r.service, r.kinds)

		return false
	}

	// A shutdown cut the action short: not a failed attempt.
	if ctx.Err() != nil {
		return false
	}

	p.failures[r.service]++

	if p.failures[r.service] >= maxAttempts {
		delete(p.failures, r.service)
		logger.ErrorContext(ctx, "Giving up on service action after repeated failures",
			"service", r.service, "action", string(r.action), "attempts", maxAttempts, "error", err)

		return false
	}

	logger.WarnContext(ctx, "Service action failed, will retry next cycle",
		"service", r.service, "action", string(r.action), "error", err)

	return true
}

// record merges the restarts into the pending set, restarting each service's
// quiet window at now. The latest action of a service wins.
func (p *Policy) record(restarts []plan.Restart, now time.Time) {
	for _, e := range restarts {
		r := p.pending[e.Service]
		if r == nil {
			r = &pendingRestart{}
			p.pending[e.Service] = r
		}

		r.action = e.Action

		for _, reason := range plan.Strings(e.Reasons) {
			if !slices.Contains(r.reasons, reason) {
				r.reasons = append(r.reasons, reason)
			}
		}

		for _, kind := range reasonKinds(e.Reasons) {
			if !slices.Contains(r.kinds, kind) {
				r.kinds = append(r.kinds, kind)
			}
		}

		r.lastRequest = now
	}
}

// reasonKinds returns the distinct kinds of reasons, sorted.
func reasonKinds(reasons []plan.Reason) []string {
	kinds := make([]string, 0, len(reasons))

	for i := range reasons {
		kind := string(reasons[i].Kind)
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}

	slices.Sort(kinds)

	return kinds
}

// process runs the manager's queue once. Config-driven restarts never cascade
// through DEPENDS, so no enabled-service lookup is given (the manager is shared
// with the watchdog, which does cascade).
func (p *Policy) process(ctx context.Context) {
	if err := p.mgr.ProcessRestarts(ctx, nil); err != nil {
		// A shutdown interrupted the restarts; the manager already logged the
		// pending ones. A normal stop is not an error.
		if ctx.Err() != nil {
			return
		}

		logger.ErrorContext(ctx, "Error during service restarts",
			"error", err)
	}
}
