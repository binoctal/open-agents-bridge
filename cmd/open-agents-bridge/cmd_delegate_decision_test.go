package main

import (
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

func TestDelegateDecisionAddReachesTheBridge(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, func(req delegation.EntryRequest) []string {
		return []string{`{"type":"result","result":{"command":"decision-add","delegationId":"` + req.DelegationID + `","status":"ok","decisionId":"D1","registry":"/repo/docs/decisions/LOCKED.yaml","sha256":"abc"}}`}
	})
	code := c.run(t, "delegate", "decision", "add", "-d", testMachineName,
		"--id", testDelegation, "--repo", "../sibling",
		"--decision", "嵌入画布左侧导航固定 160px",
		"--paths", "apps/web/src/canvas/**",
		"--guards", "apps/web/src/canvas/layout.test.tsx",
		"--pins", "apps/web/src/canvas/Layout.tsx:SIDEBAR_WIDTH = 160",
		"--mode", "warn", "--review-by", "2027-01-01", "--source", "用户说固定")
	if code != delegation.ExitOK {
		t.Fatalf("decision add: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	asked := b.asked(t)
	if len(asked) != 1 {
		t.Fatalf("%d requests", len(asked))
	}
	req := asked[0]
	if req.Command != delegation.CmdDecisionAdd || req.DelegationID != testDelegation || req.Repo != "../sibling" ||
		req.Decision != "嵌入画布左侧导航固定 160px" || req.Paths != "apps/web/src/canvas/**" ||
		req.Guards != "apps/web/src/canvas/layout.test.tsx" || req.Pins != "apps/web/src/canvas/Layout.tsx:SIDEBAR_WIDTH = 160" ||
		req.Mode != "warn" || req.ReviewBy != "2027-01-01" || req.Source != "用户说固定" {
		t.Fatalf("request = %+v", req)
	}
}

func TestDelegateDecisionRetireAndListReachTheBridge(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, func(req delegation.EntryRequest) []string {
		switch req.Command {
		case delegation.CmdDecisionRetire:
			return []string{`{"type":"result","result":{"command":"decision-retire","delegationId":"` + req.DelegationID + `","status":"ok","decisionId":"` + req.Decision + `"}}`}
		case delegation.CmdDecisionList:
			return []string{`{"type":"result","result":{"command":"decision-list","delegationId":"` + req.DelegationID + `","status":"ok","entries":[],"text":"D1 [warn] 测试\n"}}`}
		}
		return nil
	})
	if code := c.run(t, "delegate", "decision", "retire", "-d", testMachineName,
		"--id", testDelegation, "--repo", "../sibling", "--decision", "D1", "--user-said", "用户说不用锁了"); code != delegation.ExitOK {
		t.Fatalf("retire: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if code := c.run(t, "delegate", "decision", "list", "-d", testMachineName, "--id", testDelegation, "--repo", "../sibling"); code != delegation.ExitOK {
		t.Fatalf("list: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	asked := b.asked(t)
	if len(asked) != 2 {
		t.Fatalf("%d requests", len(asked))
	}
	if asked[0].Command != delegation.CmdDecisionRetire || asked[0].Decision != "D1" || asked[0].Reason != "用户说不用锁了" || asked[0].Repo != "../sibling" {
		t.Fatalf("retire request = %+v", asked[0])
	}
	if asked[1].Command != delegation.CmdDecisionList || asked[1].DelegationID != testDelegation || asked[1].Repo != "../sibling" {
		t.Fatalf("list request = %+v", asked[1])
	}
	if !strings.Contains(c.out.String(), "D1 [warn] 测试") {
		t.Fatalf("list output does not print the bridge's text:\n%s", c.out.String())
	}
}

func TestDelegateDecisionUsageErrorsStayLocal(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"decision too long", []string{"decision", "add", "--id", testDelegation, "--decision", strings.Repeat("字", 61), "--paths", "x", "--guards", "y"}, "over 60"},
		{"missing paths", []string{"decision", "add", "--id", testDelegation, "--decision", "定案", "--guards", "y"}, "--paths is required"},
		{"missing retire user words", []string{"decision", "retire", "--id", testDelegation, "--decision", "D1"}, "--user-said is required"},
		{"repo without id", []string{"decision", "list", "--repo", "../sibling"}, "--repo only goes with --id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cli := newCLI(t)
			args := append([]string{"delegate"}, c.args...)
			if code := cli.run(t, args...); code != delegation.ExitUsage {
				t.Fatalf("exit code %d, want %d; output:\n%s%s", code, delegation.ExitUsage, cli.out.String(), cli.errs.String())
			}
			if len(cli.dials) != 0 {
				t.Fatalf("a wrong command line reached the bridge: %v", cli.dials)
			}
			if !strings.Contains(cli.errs.String(), c.want) {
				t.Fatalf("stderr lacks %q:\n%s", c.want, cli.errs.String())
			}
		})
	}
}
