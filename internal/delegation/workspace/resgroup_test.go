//go:build linux

package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/resgroup"
)

// The verify command and the install command run capped in the delegation
// resource group, and stop their scope once they are over — however they
// ended (ADR 0013, Q1). All against a fake of the systemd layer: no test
// starts a real scope.

// resgroupFake is workspace's fake of the systemd layer (resgroup.Runner).
type resgroupFake struct {
	mu       sync.Mutex
	probeErr error
	stops    []string
}

func (f *resgroupFake) Probe([]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeErr
}

func (f *resgroupFake) Stop(env []string, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, unit)
	return nil
}

// The caps on the shared slice are the resgroup package's own concern; the
// fake grants them.
func (f *resgroupFake) EnsureSlice([]string, int, int) error { return nil }

func (f *resgroupFake) TotalMemoryMB() int { return 65536 }

func (f *resgroupFake) stopped() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stops...)
}

// capturedShell is what the fake process layer of runShell was handed.
type capturedShell struct {
	mu    sync.Mutex
	name  string
	args  []string
	fired bool
}

// captureShellProcess replaces the layer that runs runShell's process, so
// the command is captured — the systemd-run wrap of the resource group, or
// the nice fallback — and answered with a clean exit without anything
// starting.
func captureShellProcess(t *testing.T, answer func(cmd *exec.Cmd) error) *capturedShell {
	t.Helper()
	c := &capturedShell{}
	prev := runShellProcess
	runShellProcess = func(cmd *exec.Cmd) error {
		c.mu.Lock()
		c.name, c.args, c.fired = cmd.Path, cmd.Args, true
		c.mu.Unlock()
		if answer == nil {
			fine := exec.Command("sh", "-c", "exit 0")
			if err := fine.Run(); err != nil {
				t.Errorf("the stand-in clean exit failed: %v", err)
			}
			cmd.ProcessState = fine.ProcessState
			return nil
		}
		return answer(cmd)
	}
	t.Cleanup(func() { runShellProcess = prev })
	return c
}

func (c *capturedShell) command() (string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name, c.args
}

// assertCappedShell says the captured command line is the systemd-run wrap
// with the caps of the group (C1).
func assertCappedShell(t *testing.T, name string, args []string) string {
	t.Helper()
	if filepath.Base(name) != "systemd-run" {
		t.Fatalf("the command runs through %q, want systemd-run", name)
	}
	joined := strings.Join(args, " ")
	unit := ""
	for _, a := range args {
		if strings.HasPrefix(a, "--unit=") {
			unit = strings.TrimPrefix(a, "--unit=")
		}
	}
	if !strings.HasPrefix(unit, "oadelegation-run-") || !strings.HasSuffix(unit, ".scope") {
		t.Errorf("the scope is %q, want an oadelegation-run-*.scope", unit)
	}
	for _, want := range []string{
		"--user --scope", "--slice=" + resgroup.DelegationSlice,
		"-p CPUQuota=", "-p MemoryMax=", "-p MemorySwapMax=0",
		"-p OOMPolicy=continue", "--nice=" + strconv.Itoa(resgroup.NiceLevel),
		"sh -c ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("the wrapped command line misses %q: %q", want, joined)
		}
	}
	return unit
}

// The verify command of a delegation runs in the resource group, and its
// scope is stopped when it is over — a clean exit included (C1, Q1).
func TestTheVerifyCommandRunsCappedAndStopsItsScope(t *testing.T) {
	f := &resgroupFake{}
	restore := resgroup.SetRunner(f)
	t.Cleanup(func() {
		restore()
		resgroup.Configure(true, 0, 0)
	})
	resgroup.Configure(true, 4, 4096)
	captured := captureShellProcess(t, nil)

	v := RunVerify(context.Background(), t.TempDir(), "echo fine", os.Environ())

	if v.ExitCode != 0 || v.Problem != "" {
		t.Fatalf("verify = %+v, want a clean run through the fake layer", v)
	}
	name, args := captured.command()
	unit := assertCappedShell(t, name, args)
	stops := f.stopped()
	if len(stops) != 1 || stops[0] != unit {
		t.Fatalf("stops = %q, want exactly the scope of the command (%q)", stops, unit)
	}
}

// The install command runs in the resource group, and its scope is stopped
// when it is over (C1, Q1).
func TestTheInstallCommandRunsCappedAndStopsItsScope(t *testing.T) {
	f := &resgroupFake{}
	restore := resgroup.SetRunner(f)
	t.Cleanup(func() {
		restore()
		resgroup.Configure(true, 0, 0)
	})
	resgroup.Configure(true, 4, 4096)
	captured := captureShellProcess(t, nil)
	tree, _ := newWorkspace(t)

	out, err := InstallDeps(context.Background(), tree, "echo installing")

	if err != nil {
		t.Fatalf("InstallDeps: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("output = %q, want nothing from the fake layer", out)
	}
	name, args := captured.command()
	unit := assertCappedShell(t, name, args)
	stops := f.stopped()
	if len(stops) != 1 || stops[0] != unit {
		t.Fatalf("stops = %q, want exactly the scope of the command (%q)", stops, unit)
	}
}

// A machine whose group degraded to nice still runs the verify command and
// still answers it (C2).
func TestVerifyStillRunsWhenTheGroupIsDegraded(t *testing.T) {
	f := &resgroupFake{probeErr: errors.New("用户级 systemd 创建不了 scope：down")}
	restore := resgroup.SetRunner(f)
	t.Cleanup(func() {
		restore()
		resgroup.Configure(true, 0, 0)
	})
	resgroup.Configure(true, 4, 4096)

	v := RunVerify(context.Background(), t.TempDir(), "echo degraded-ok", os.Environ())

	if v.ExitCode != 0 || v.Problem != "" {
		t.Fatalf("verify = %+v, want the command to have run anyway", v)
	}
	if !strings.Contains(v.Output, "degraded-ok") {
		t.Fatalf("verify output = %q, want the command's own output", v.Output)
	}
	if len(f.stopped()) != 0 {
		t.Fatalf("stops = %q, want nothing stopped outside a scope", f.stopped())
	}
}
