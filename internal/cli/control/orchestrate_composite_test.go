// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zextras/carbonio-configd/internal/services"
)

// compositeStopEnv is an orchestrator over the store, antivirus and antispam
// composites of the default registry (same members, same order, freshclam not a
// Component) whose members record their stops and go down when stopped.
type compositeStopEnv struct {
	o       *orchestrator
	running map[string]bool
	calls   []string
}

func newCompositeStopEnv(t *testing.T, up ...string) *compositeStopEnv {
	t.Helper()

	env := &compositeStopEnv{running: map[string]bool{}}
	registry := map[string]*services.ServiceDef{}

	leaf := func(name string, component bool) {
		registry[name] = &services.ServiceDef{
			Name: name, DisplayName: name, Component: component,
			CustomStop: func(context.Context, *services.ServiceDef) error {
				env.calls = append(env.calls, "stop "+name)
				env.running[name] = false

				return nil
			},
		}
	}

	leaf("appserver-db", true)
	leaf("mailbox", true)
	leaf("antispam-db", true)
	leaf("amavis", true)
	leaf("clamd", true)
	leaf("freshclam", false)

	registry["antivirus"] = &services.ServiceDef{
		Name: "antivirus", DisplayName: "antivirus",
		Members:            []string{"amavis", "clamd", "freshclam"},
		StopMembersForward: true,
	}
	registry["store"] = &services.ServiceDef{
		Name: "store", DisplayName: "store",
		Members: []string{"appserver-db", "mailbox"},
	}
	registry["antispam"] = &services.ServiceDef{
		Name: "antispam", DisplayName: "antispam",
		Members:            []string{"antispam-db", "amavis"},
		StopMembersForward: true,
	}

	o, _ := testOrchestrator(registry, map[string]string{"zimbra_server_hostname": "h.example.com"})
	o.svcStatus = func(_ context.Context, name string) (bool, error) { return env.running[name], nil }
	env.o = o

	for _, name := range up {
		env.running[name] = true
	}

	return env
}

func TestControlStop_Composites(t *testing.T) {
	tests := []struct {
		name      string
		up        []string
		wantCalls []string
	}{
		{
			// freshclam is its own stop target and goes first, so antivirus
			// is partly down when it is visited: clamd must still stop.
			name: "freshclam already stopped, amavis and clamd running",
			up:   []string{"amavis", "clamd"},
			wantCalls: []string{
				"stop amavis", "stop clamd", "stop freshclam",
			},
		},
		{
			// antivirus stops amavis (antivirus 90 before antispam 80), yet
			// antispam still has antispam-db to stop.
			name: "antispam-db keeps antispam stopping after antivirus stopped amavis",
			up:   []string{"amavis", "clamd", "antispam-db"},
			wantCalls: []string{
				"stop amavis", "stop clamd", "stop freshclam",
				"stop antispam-db", "stop amavis",
			},
		},
		{
			name: "every member running",
			up:   []string{"amavis", "clamd", "freshclam", "antispam-db"},
			wantCalls: []string{
				"stop freshclam",
				"stop amavis", "stop clamd", "stop freshclam",
				"stop antispam-db", "stop amavis",
			},
		},
		{
			// store stops its members in reverse start order: mailbox, then
			// the database it still has running.
			name:      "mailbox down, appserver-db running stops store",
			up:        []string{"appserver-db"},
			wantCalls: []string{"stop mailbox", "stop appserver-db"},
		},
		{
			name:      "fully stopped composites are skipped",
			wantCalls: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCompositeStopEnv(t, tt.up...)

			c, out := newConsole()

			if rc := env.o.controlStop(context.Background(), c); rc != 0 {
				t.Errorf("rc = %d, want 0", rc)
			}

			if !slices.Equal(env.calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", env.calls, tt.wantCalls)
			}

			want := slices.Contains(tt.wantCalls, "stop clamd")
			if got := strings.Contains(out.String(), "Stopping antivirus"); got != want {
				t.Errorf("stdout = %q, want antivirus stop = %v", out, want)
			}
		})
	}
}

// A composite whose members cannot be probed is still stopped, as a service
// whose probe fails is; one running member answers regardless of a failing one.
func TestRunningForStop_CompositeProbeErrors(t *testing.T) {
	t.Parallel()

	env := newCompositeStopEnv(t)
	c, _ := newConsole()

	env.o.svcStatus = func(context.Context, string) (bool, error) { return false, errBoom }

	if !env.o.runningForStop(context.Background(), c, "antivirus") {
		t.Error("a composite whose members cannot be probed must still be stopped")
	}

	env.o.svcStatus = func(_ context.Context, name string) (bool, error) {
		if name == "amavis" {
			return false, errBoom
		}

		return name == "clamd", nil
	}

	if !env.o.runningForStop(context.Background(), c, "antivirus") {
		t.Error("a running member must make the composite stoppable")
	}

	env.o.svcStatus = func(context.Context, string) (bool, error) { return false, nil }

	if env.o.runningForStop(context.Background(), c, "antivirus") {
		t.Error("a composite with every member stopped must be skipped")
	}
}
