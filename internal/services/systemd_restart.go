// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zextras/carbonio-configd/internal/logger"
	"github.com/zextras/carbonio-configd/internal/plan"
	"github.com/zextras/carbonio-configd/internal/sys"
)

// tryReloadOrRestartAction is the systemctl verb of a systemd-mode config
// restart: reload the units that support it, restart the others, and leave a
// unit that is not running alone.
const tryReloadOrRestartAction = "try-reload-or-restart"

// tryRestartAction is the systemctl verb for the units of services marked
// RestartOnConfigChange: restart them if they are running, never reload.
const tryRestartAction = "try-restart"

// UnresolvedServiceError is the error ServiceTryReloadOrRestart reports for a
// service it cannot map to systemd units (unknown name, or no unit). It
// concerns that service only: the units of the others are still reloaded.
type UnresolvedServiceError struct {
	Service string
	Err     error
}

func (e *UnresolvedServiceError) Error() string { return e.Err.Error() }

func (e *UnresolvedServiceError) Unwrap() error { return e.Err }

// SystemctlCallError is the failure of one systemctl call of
// ServiceTryReloadOrRestart. It concerns the Services that had a unit in that
// call only: the other call, and the services in it, are unaffected.
type SystemctlCallError struct {
	Services []string
	Err      error
}

func (e *SystemctlCallError) Error() string { return e.Err.Error() }

func (e *SystemctlCallError) Unwrap() error { return e.Err }

// ServiceTryReloadOrRestart applies a config change to running services on a
// systemd host with one "systemctl try-reload-or-restart <units>" for the
// units of all of them, each unit listed once: the units that can reload do so,
// the others are restarted, and a unit that is not running is left stopped
// (starting it is a separate decision). A unit shared by several services
// (carbonio-mailthreat.service is in amavis, antivirus and antispam) is
// therefore reloaded once, not once per service: amavisd dies on a second HUP
// that arrives while it re-executes after the first one (CO-4987). The units
// of a service marked RestartOnConfigChange go to a second call,
// "systemctl try-restart", and are left out of the first one. Services whose
// lifecycle configd only observes are left alone. It never touches a process
// directly; the caller must be in systemd mode.
//
// The error joins an *UnresolvedServiceError for each service without units
// and a *SystemctlCallError for each failed systemctl call, naming the
// services that put a unit in it. A service whose unit moved to the try-restart
// call because a RestartOnConfigChange service shares it is not named for that
// call: retrying the RestartOnConfigChange service restarts the unit again,
// while retrying the other one would reload its remaining units too
// (antivirus holds carbonio-mailthreat.service next to clamd's
// carbonio-antivirus.service).
func (c *Controller) ServiceTryReloadOrRestart(ctx context.Context, names ...string) error {
	ctx = logger.ContextWithComponentOnce(ctx, serviceCliComponent)

	var (
		units, restartUnits   []string
		reloaders, restarters []resolvedService
		errs                  []error
	)

	for _, name := range names {
		def := c.LookupService(name)
		if def == nil {
			errs = append(errs, &UnresolvedServiceError{name, fmt.Errorf(errUnknownService, name)})

			continue
		}

		if def.ExternallyManaged {
			logger.DebugContext(ctx, "Service is externally managed, not reloading", "service", name)

			continue
		}

		if len(def.SystemdUnits) == 0 {
			errs = append(errs, &UnresolvedServiceError{name, fmt.Errorf("service %s has no systemd unit", name)})

			continue
		}

		if def.RestartOnConfigChange {
			restarters = append(restarters, resolvedService{name, def.SystemdUnits})
			restartUnits = appendMissing(restartUnits, def.SystemdUnits)
		} else {
			reloaders = append(reloaders, resolvedService{name, def.SystemdUnits})
			units = appendMissing(units, def.SystemdUnits)
		}
	}

	// A unit that is restarted is not also reloaded.
	units = slices.DeleteFunc(units, func(u string) bool { return slices.Contains(restartUnits, u) })

	errs = append(errs,
		c.systemctlUnits(ctx, tryReloadOrRestartAction, reloaders, units),
		c.systemctlUnits(ctx, tryRestartAction, restarters, restartUnits))

	return errors.Join(errs...)
}

// resolvedService is a service of ServiceTryReloadOrRestart, under the name it
// was requested by (an alias such as sasl included), with its units.
type resolvedService struct {
	name  string
	units []string
}

// servicesWithUnits returns the services with a unit among units.
func servicesWithUnits(resolved []resolvedService, units []string) []string {
	var out []string

	for _, s := range resolved {
		if slices.ContainsFunc(s.units, func(u string) bool { return slices.Contains(units, u) }) {
			out = appendMissing(out, []string{s.name})
		}
	}

	return out
}

// appendMissing appends to dst the units it does not hold yet, in order.
func appendMissing(dst, units []string) []string {
	for _, unit := range units {
		if !slices.Contains(dst, unit) {
			dst = append(dst, unit)
		}
	}

	return dst
}

// failedUnits returns the units of a failed systemctl call that its output
// names ("Failed to try-reload-or-restart X.service: Unit X.service not
// found.", "Job for X.service failed because ..."), in call order. A unit is
// matched as a whole word, so carbonio-mta.service does not match
// carbonio-postfix-mta.service. The "Warning:" lines are left out: systemctl
// warns about any unit whose file changed on disk, failed or not.
func failedUnits(output string, units []string) []string {
	output = strings.Join(slices.DeleteFunc(strings.Split(output, "\n"), func(l string) bool {
		return strings.HasPrefix(l, "Warning:")
	}), "\n")

	words := strings.FieldsFunc(output, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.@:\\", r))
	})

	// A sentence ending right after the unit name leaves its period on the word.
	for i, w := range words {
		words[i] = strings.TrimRight(w, ".:")
	}

	return slices.DeleteFunc(slices.Clone(units), func(u string) bool { return !slices.Contains(words, u) })
}

// systemctlUnits runs one systemctl call of ServiceTryReloadOrRestart on
// units; with no units it does nothing. A failure is a *SystemctlCallError
// naming the services with a unit the output reports as failed, or, when it
// names none (systemd not booted, a timeout, an unexpected message), all the
// services with a unit in the call.
func (c *Controller) systemctlUnits(ctx context.Context, action string, resolved []resolvedService, units []string) error {
	if len(units) == 0 {
		return nil
	}

	names := servicesWithUnits(resolved, units)

	if !c.systemd.IsBooted() {
		return &SystemctlCallError{names, ErrSystemdNotBooted}
	}

	logger.InfoContext(ctx, "Reloading or restarting services via systemctl",
		"action", action, "services", names, "units", units)

	args := append([]string{action}, units...)

	// #nosec G204 — fixed binary path; the units come from the internal registry
	output, err := sys.CombinedOutput(ctx, c.env.Exec, systemctlBin, args...)
	if err != nil {
		if failed := failedUnits(string(output), units); len(failed) > 0 {
			names = servicesWithUnits(resolved, failed)
		}

		return &SystemctlCallError{names, fmt.Errorf("%s %s: %s: %w", action, strings.Join(units, " "),
			strings.TrimSpace(string(output)), err)}
	}

	return nil
}

// hostBackend is what only the host Controller offers: the systemd mode, the
// systemd restart verb and the shared process snapshot. A hook backend (pods)
// replaces the host service control, so none of it applies there.
type hostBackend interface {
	IsSystemdMode() bool
	ServiceTryReloadOrRestart(ctx context.Context, names ...string) error
	WithProcessSnapshot(ctx context.Context) context.Context
}

var _ hostBackend = (*Controller)(nil)

// IsSystemdMode reports whether the services are managed through systemd
// units (a Carbonio role target is enabled); see Controller.IsSystemdMode. A
// manager over a hook backend is never in systemd mode: the hooks decide what
// a restart does.
func (sm *ServiceManager) IsSystemdMode() bool {
	host, ok := sm.ctl.(hostBackend)

	return ok && host.IsSystemdMode()
}

// TryReloadOrRestart carries out the ActionRestart entries of a plan on a
// systemd host: one try-reload-or-restart of the units of all services, each
// unit once (see Controller.ServiceTryReloadOrRestart). With DisableRestarts
// set nothing is executed and the services are only logged, as
// ProcessRestarts does.
func (sm *ServiceManager) TryReloadOrRestart(ctx context.Context, services ...string) error {
	ctx = logger.ContextWithComponentOnce(ctx, "services")

	names := make([]string, len(services))
	for i, service := range services {
		names[i] = strings.ToLower(service)
	}

	if sm.DisableRestarts {
		logger.DebugContext(ctx, "[DRY-RUN] Would reload or restart services", "services", names)

		return nil
	}

	host, ok := sm.ctl.(hostBackend)
	if !ok {
		return fmt.Errorf("services %v: the backend has no systemd restart", names)
	}

	return host.ServiceTryReloadOrRestart(ctx, names...)
}

// ApplySystemd carries out a start or stop plan entry on a systemd host:
// ActionStart and ActionStop start or stop the service's units. Restarts go
// through TryReloadOrRestart, which takes all of them at once; any other
// action (notably ActionPendingRestart, which is never executed) is rejected.
// With DisableRestarts set nothing is executed and the entry is only logged,
// as ProcessRestarts does.
func (sm *ServiceManager) ApplySystemd(ctx context.Context, service string, action plan.Action) error {
	ctx = logger.ContextWithComponentOnce(ctx, "services")
	service = strings.ToLower(service)

	if sm.DisableRestarts {
		logger.DebugContext(ctx, "[DRY-RUN] Would apply systemd action",
			"service", service, "action", string(action))

		return nil
	}

	switch action {
	case plan.ActionStart:
		// No rewrite: the daemon's own cycle has written the files (see ControlProcess).
		return sm.ctl.ServiceStart(WithNoRewriteContext(ctx), service)
	case plan.ActionStop:
		return sm.ctl.ServiceStop(ctx, service)
	case plan.ActionPendingRestart:
		return fmt.Errorf("action %q of service %s is never executed", action, service)
	default:
		return fmt.Errorf("invalid action %q for service %s", action, service)
	}
}

// WithProcessSnapshot returns ctx carrying a process-table snapshot shared by
// the status probes made with it; see Controller.WithProcessSnapshot.
func (sm *ServiceManager) WithProcessSnapshot(ctx context.Context) context.Context {
	if host, ok := sm.ctl.(hostBackend); ok {
		return host.WithProcessSnapshot(ctx)
	}

	return ctx
}
