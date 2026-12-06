//go:build linux

package delegation

import (
	"errors"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/resgroup"
)

// `delegate status` and the resource group (ADR 0013, decision 7 / C2, Q2):
// a machine the group degraded on says so in the notices — with the reason —
// and a healthy group, or one turned off on purpose, says nothing.

// The report carries whatever the resource-cap notice says: the entry pipes
// it into the notices, never into the problems.
func TestReadinessCarriesTheResourceCapNotice(t *testing.T) {
	er := newEntryRig(t)
	er.entry.opt.ResourceCapNotice = func() string { return "资源组告知：测试原因" }

	res, _ := askReadiness(t, er.entry, "req-cap-1")
	said := strings.Join(res.Notices, "\n")
	if !strings.Contains(said, "资源组告知：测试原因") {
		t.Fatalf("notices %q do not carry the resource-cap notice", res.Notices)
	}
	if !res.Ready {
		t.Error("a resource-cap notice changed the readiness; it only informs")
	}
}

// A group that fell back to priority alone is named in the notices, with the
// reason of the fallback; back in working order, the notices fall silent
// about it again.
func TestReadinessTellsOfADegradedResourceGroup(t *testing.T) {
	f := &degradedRunner{probeErr: errors.New("用户级 systemd 创建不了 scope：Failed to connect to bus")}
	restore := resgroup.SetRunner(f)
	t.Cleanup(func() {
		restore()
		resgroup.Configure(true, 0, 0)
	})
	resgroup.Configure(true, 4, 4096)
	er := newEntryRig(t)
	er.entry.opt.ResourceCapNotice = resgroup.StatusNotice

	// One delegated command is what degrades the group and records why.
	if _, _, _, launch := resgroup.Wrap(resgroup.RunUnit(), "sh", nil, []string{"PATH=/bin", "XDG_RUNTIME_DIR=/run/user/0"}); launch.Unit() != "" {
		t.Fatal("the wrap entered a scope although the user systemd is down")
	}

	res, _ := askReadiness(t, er.entry, "req-cap-2")
	said := strings.Join(res.Notices, "\n")
	for _, want := range []string{"退回只降优先级", "Failed to connect to bus"} {
		if !strings.Contains(said, want) {
			t.Fatalf("notices %q do not say %q", res.Notices, want)
		}
	}

	// The group works again: nothing worth reporting is left.
	f.probeErr = nil
	if name, _, _, _ := resgroup.Wrap(resgroup.RunUnit(), "sh", nil, []string{"PATH=/bin", "XDG_RUNTIME_DIR=/run/user/0"}); name != "systemd-run" {
		t.Fatalf("the wrap did not recover: %q", name)
	}
	res, _ = askReadiness(t, er.entry, "req-cap-3")
	if said := strings.Join(res.Notices, "\n"); strings.Contains(said, "资源组") {
		t.Fatalf("notices still tell of a degradation that is over: %q", res.Notices)
	}
}

// degradedRunner is delegation's fake of the systemd layer (resgroup.Runner).
type degradedRunner struct{ probeErr error }

func (d *degradedRunner) Probe([]string) error                 { return d.probeErr }
func (d *degradedRunner) EnsureSlice([]string, int, int) error { return nil }
func (d *degradedRunner) Stop([]string, string) error          { return nil }
func (d *degradedRunner) TotalMemoryMB() int                   { return 65536 }
