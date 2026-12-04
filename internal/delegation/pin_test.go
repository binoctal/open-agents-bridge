package delegation

import (
	"strings"
	"testing"
	"time"
)

// pinDelegation pins settings on the rig's delegation, as init does.
func pinDelegation(t *testing.T, r *rig, s Settings, source string) {
	t.Helper()
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	d.Pinned = &PinnedCard{Settings: s, Source: source, PinnedAt: time.Now()}
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
}

// ADR 0004: a delegation keeps the card it was made with. The card changing
// on the page afterwards reaches new delegations only.
func TestRoundUsesThePinnedCard(t *testing.T) {
	r := newRig(t)
	pinned := r.copyConfig().Settings
	pinned.Templates.Task = "钉住的模板：{{message}}"
	pinDelegation(t, r, pinned, "project")

	live := r.copyConfig()
	live.Settings.Templates.Task = "页面上新改的模板：{{message}}"
	r.setConfig(live)

	res := r.wait(r.submit(RoleImplementer, "做事"))
	assertStatus(t, res, StatusCompleted)
	prompts := r.prompts(RoleImplementer)
	if len(prompts) == 0 || !strings.Contains(prompts[0], "钉住的模板：做事") {
		t.Fatalf("prompts = %q; want the pinned template", prompts)
	}
	if strings.Contains(prompts[0], "页面上新改的模板") {
		t.Fatal("the round used the card as it is now, not the pinned one")
	}
	if r.config().Settings.Templates.Task != live.Settings.Templates.Task {
		t.Fatal("pinning changed the config the cloud sent")
	}
}

// A delegation made before pinning existed runs on the live card.
func TestRoundWithoutAPinUsesTheLiveCard(t *testing.T) {
	r := newRig(t)
	live := r.copyConfig()
	live.Settings.Templates.Task = "现在的模板：{{message}}"
	r.setConfig(live)

	assertStatus(t, r.wait(r.submit(RoleImplementer, "做事")), StatusCompleted)
	if prompts := r.prompts(RoleImplementer); len(prompts) == 0 || !strings.Contains(prompts[0], "现在的模板：做事") {
		t.Fatalf("prompts = %q; want the live template", prompts)
	}
}

// The pinned row names a profile the cloud no longer sends for the role: the
// round is refused with the way out, init --id … --refresh.
func TestRoundRefusesAPinnedProfileTheCloudNoLongerSends(t *testing.T) {
	r := newRig(t)
	pinned := r.copyConfig().Settings
	row := pinned.Roles[RoleImplementer]
	row.Identity.ProfileID = "p-old"
	pinned.Roles = map[string]RoleConfig{
		RoleCommander:   pinned.Roles[RoleCommander],
		RoleImplementer: row,
		RoleReviewer:    pinned.Roles[RoleReviewer],
		RoleAcceptor:    pinned.Roles[RoleAcceptor],
	}
	pinDelegation(t, r, pinned, "account")

	res := r.wait(r.submit(RoleImplementer, "做事"))
	assertStatus(t, res, StatusRefused)
	if !strings.Contains(res.Reason, "init --id "+r.id+" --refresh") {
		t.Fatalf("reason = %q; want it to name init --id … --refresh", res.Reason)
	}
	if r.count(RoleImplementer) != 0 {
		t.Fatal("a refused round started a model process")
	}
}

// init pins the card and says which one; --id keeps the pin; --id --refresh
// takes the card as it is now.
func TestEntryInitPinsTheCard(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")

	c := dialEntry(t, er.entry)
	_, res, _ := readInit(t, c, initRequest("req-1", r.repo, "web", ""))
	if res.Status != "ok" {
		t.Fatalf("init = %+v", res)
	}
	if res.Card != "account" || !strings.Contains(res.CardNote, "已钉在这个委托上") || res.Repinned {
		t.Fatalf("card = %q, note = %q, repinned = %v", res.Card, res.CardNote, res.Repinned)
	}
	d, err := er.store.Load(res.DelegationID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Pinned == nil || d.Pinned.Settings.Templates.Task != r.config().Settings.Templates.Task {
		t.Fatalf("pinned = %+v; want the card init saw", d.Pinned)
	}
	first := d.Pinned.PinnedAt

	live := r.copyConfig()
	live.Settings.Templates.Task = "新模板：{{message}}"
	r.setConfig(live)

	_, again, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-2", "", "", res.DelegationID))
	if again.Status != "ok" || again.Repinned {
		t.Fatalf("init --id = %+v", again)
	}
	if d, _ = er.store.Load(res.DelegationID); d.Pinned.Settings.Templates.Task == live.Settings.Templates.Task {
		t.Fatal("init --id without --refresh took the new card")
	}

	refresh := initRequest("req-3", "", "", res.DelegationID)
	refresh.Refresh = true
	_, re, _ := readInit(t, dialEntry(t, er.entry), refresh)
	if re.Status != "ok" || !re.Repinned || !strings.Contains(re.CardNote, "换成了委托页现在的") {
		t.Fatalf("init --id --refresh = %+v", re)
	}
	d, _ = er.store.Load(res.DelegationID)
	if d.Pinned.Settings.Templates.Task != live.Settings.Templates.Task || d.Pinned.PinnedAt.Before(first) {
		t.Fatalf("pinned after --refresh = %+v", d.Pinned)
	}
}

// A delegation recorded before pinning existed gets its pin on init --id.
func TestEntryInitPinsAnOldDelegation(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")

	_, res, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-1", "", "", r.id))
	if res.Status != "ok" || !res.Repinned || res.Card != "account" {
		t.Fatalf("init --id of an unpinned delegation = %+v", res)
	}
	if d, _ := er.store.Load(r.id); d.Pinned == nil {
		t.Fatal("the old delegation is still unpinned")
	}
}
