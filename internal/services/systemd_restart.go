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
// and the failure of the systemctl call, which concerns all the others.
func (c *Controller) ServiceTryReloadOrRestart(ctx context.Context, names ...string) error {
	ctx = logger.ContextWithComponentOnce(ctx, serviceCliComponent)

	var (
		units, restartUnits []string
		errs                []error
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
			restartUnits = appendMissing(restartUnits, def.SystemdUnits)
		} else {
			units = appendMissing(units, def.SystemdUnits)
		}
	}

	// A unit that is restarted is not also reloaded.
	units = slices.DeleteFunc(units, func(u string) bool { return slices.Contains(restartUnits, u) })

	errs = append(errs,
		c.systemctlUnits(ctx, tryReloadOrRestartAction, names, units),
		c.systemctlUnits(ctx, tryRestartAction, names, restartUnits))

	return errors.Join(errs...)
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

// systemctlUnits runs one systemctl call of ServiceTryReloadOrRestart; with no
// units it does nothing.
func (c *Controller) systemctlUnits(ctx context.Context, action string, names, units []string) error {
	if len(units) == 0 {
		return nil
	}

	if !c.systemd.IsBooted() {
		return ErrSystemdNotBooted
	}

	logger.InfoContext(ctx, "Reloading or restarting services via systemctl",
		"action", action, "services", names, "units", units)

	args := append([]string{action}, units...)

	// #nosec G204 — fixed binary path; the units come from the internal registry
	output, err := sys.CombinedOutput(ctx, c.env.Exec, systemctlBin, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %s: %w", action, strings.Join(units, " "),
			strings.TrimSpace(string(output)), err)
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
