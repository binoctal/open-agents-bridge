package delegation

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// pinDelegation records settings as the card the rig's delegation last ran
// with, as init and every round do.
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

// Hot reload (ADR 0004 revision 2026-12-05): a round runs on the delegation
// page's card as it is now, says what changed since the last round, and
// records the new card.
func TestRoundFollowsTheLiveCard(t *testing.T) {
	r := newRig(t)
	old := r.copyConfig().Settings
	old.Templates.Task = "上一轮的模板：{{message}}"
	pinDelegation(t, r, old, "account")

	live := r.copyConfig()
	live.Settings.Templates.Task = "页面上新改的模板：{{message}}"
	r.setConfig(live)

	res := r.wait(r.submit(RoleImplementer, "做事"))
	assertStatus(t, res, StatusCompleted)
	prompts := r.prompts(RoleImplementer)
	if len(prompts) == 0 || !strings.Contains(prompts[0], "页面上新改的模板："+ImplementerNote) {
		t.Fatalf("prompts = %q; want the live template", prompts)
	}
	if !slices.Contains(res.CardChanged, "任务模板改了") {
		t.Fatalf("cardChanged = %q; want the template change named", res.CardChanged)
	}
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Pinned == nil || d.Pinned.Settings.Templates.Task != live.Settings.Templates.Task {
		t.Fatalf("recorded card = %+v; want the one the round ran with", d.Pinned)
	}

	// The next round on the same card has nothing to say.
	again := r.wait(r.submit(RoleImplementer, "再做"))
	assertStatus(t, again, StatusCompleted)
	if len(again.CardChanged) != 0 {
		t.Fatalf("cardChanged on an unchanged card = %q", again.CardChanged)
	}
}

// A delegation made before any card was recorded runs on the live card and
// says nothing about changes.
func TestRoundWithoutAPinUsesTheLiveCard(t *testing.T) {
	r := newRig(t)
	live := r.copyConfig()
	live.Settings.Templates.Task = "现在的模板：{{message}}"
	r.setConfig(live)

	res := r.wait(r.submit(RoleImplementer, "做事"))
	assertStatus(t, res, StatusCompleted)
	if prompts := r.prompts(RoleImplementer); len(prompts) == 0 || !strings.Contains(prompts[0], "现在的模板："+ImplementerNote) {
		t.Fatalf("prompts = %q; want the live template", prompts)
	}
	if len(res.CardChanged) != 0 {
		t.Fatalf("cardChanged = %q; want none without an earlier card", res.CardChanged)
	}
	if d, _ := r.store.Load(r.id); d.Pinned == nil {
		t.Fatal("the round did not record the card it ran with")
	}
}

// The profile chosen on the page changed since the last round: the round runs
// with the new one instead of refusing, and says so.
func TestRoundTakesTheNewProfile(t *testing.T) {
	r := newRig(t)
	old := r.copyConfig().Settings
	row := old.Roles[RoleImplementer]
	row.Identity.ProfileID = "p-old"
	row.Model = "old-model"
	old.Roles = map[string]RoleConfig{
		RoleCommander:   old.Roles[RoleCommander],
		RoleImplementer: row,
		RoleReviewer:    old.Roles[RoleReviewer],
		RoleAcceptor:    old.Roles[RoleAcceptor],
	}
	pinDelegation(t, r, old, "account")

	res := r.wait(r.submit(RoleImplementer, "做事"))
	assertStatus(t, res, StatusCompleted)
	var identity, model bool
	for _, line := range res.CardChanged {
		identity = identity || strings.HasPrefix(line, "执行者的身份：") && strings.Contains(line, "p-old")
		model = model || strings.HasPrefix(line, "执行者的模型：old-model → ")
	}
	if !identity || !model {
		t.Fatalf("cardChanged = %q; want the identity and the model change", res.CardChanged)
	}
}

func TestCardChangesNamesRoleTimeoutOnlyWhenItChanges(t *testing.T) {
	base := validSettings()
	last := &PinnedCard{Settings: base, Source: "account"}
	cur := base
	roles := make(map[string]RoleConfig, len(base.Roles))
	for role, row := range base.Roles {
		roles[role] = row
	}
	row := roles[RoleReviewer]
	row.TimeoutMinutes = 30
	roles[RoleReviewer] = row
	cur.Roles = roles
	got := CardChanges(last, &Config{Settings: cur, Source: "account"})
	if !slices.Contains(got, "评审者单轮时限：未设 → 30 分钟") {
		t.Fatalf("CardChanges with a new role timeout = %q", got)
	}

	last = &PinnedCard{Settings: cur, Source: "account"}
	again := cur
	roles = make(map[string]RoleConfig, len(cur.Roles))
	for role, row := range cur.Roles {
		roles[role] = row
	}
	row = roles[RoleReviewer]
	row.TimeoutMinutes = 30
	roles[RoleReviewer] = row
	again.Roles = roles
	got = CardChanges(last, &Config{Settings: again, Source: "account"})
	for _, line := range got {
		if strings.Contains(line, "评审者单轮时限") {
			t.Fatalf("unchanged role timeout was reported: %q", got)
		}
	}

	changed := again
	roles = make(map[string]RoleConfig, len(again.Roles))
	for role, row := range again.Roles {
		roles[role] = row
	}
	row = roles[RoleReviewer]
	row.TimeoutMinutes = 20
	roles[RoleReviewer] = row
	changed.Roles = roles
	got = CardChanges(last, &Config{Settings: changed, Source: "account"})
	if !slices.Contains(got, "评审者单轮时限：30 分钟 → 20 分钟") {
		t.Fatalf("CardChanges with a changed role timeout = %q", got)
	}
}

func TestCardChangesNamesEachChange(t *testing.T) {
	base := Settings{
		Roles: map[string]RoleConfig{
			RoleImplementer: {Engine: "claude-code", Identity: Identity{Kind: "profile", ProfileID: "a"}, Model: "m1"},
			RoleReviewer:    {Engine: "claude-code", Identity: Identity{Kind: "global"}, Model: "m2"},
			RoleAcceptor:    {Engine: "claude-code", Identity: Identity{Kind: "global"}, Model: "m3"},
		},
		TimeoutMinutes: 30, ImplementerPermission: "edit", InstallCommand: "npm ci",
	}
	last := &PinnedCard{Settings: base, Source: "account"}
	if got := CardChanges(last, &Config{Settings: base, Source: "account"}); got != nil {
		t.Fatalf("same card: %q", got)
	}
	if got := CardChanges(nil, &Config{Settings: base}); got != nil {
		t.Fatalf("no earlier card: %q", got)
	}

	cur := base
	cur.Roles = map[string]RoleConfig{
		RoleImplementer: {Engine: "claude-code", Identity: Identity{Kind: "profile", ProfileID: "b"}, Model: "m1"},
		RoleReviewer:    base.Roles[RoleReviewer],
		RoleAcceptor:    {Engine: "claude-code", Identity: Identity{Kind: "global"}, Model: "m9"},
	}
	cur.TimeoutMinutes = 45
	cur.InstallCommand = "pnpm i" // no round runs on it: not reported
	got := CardChanges(last, &Config{Settings: cur, Source: "project"})
	want := []string{
		"成员配置的来源：账号默认 → 项目自己的",
		"执行者的身份：profile a → profile b",
		"验收者的模型：m3 → m9",
		"单轮时限：30 分钟 → 45 分钟",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CardChanges = %q\nwant %q", got, want)
	}
}

// init records the card and says rounds follow the page; init --id says
// whether the card changed since, and --refresh is no longer needed for it.
func TestEntryInitRecordsTheCard(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")

	c := dialEntry(t, er.entry)
	_, res, _ := readInit(t, c, initRequest("req-1", r.repo, "web", ""))
	if res.Status != "ok" {
		t.Fatalf("init = %+v", res)
	}
	if res.Card != "account" || !strings.Contains(res.CardNote, "下一轮起就按新的") || res.Repinned {
		t.Fatalf("card = %q, note = %q, repinned = %v", res.Card, res.CardNote, res.Repinned)
	}
	d, err := er.store.Load(res.DelegationID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Pinned == nil || d.Pinned.Settings.Templates.Task != r.config().Settings.Templates.Task {
		t.Fatalf("recorded = %+v; want the card init saw", d.Pinned)
	}

	live := r.copyConfig()
	live.Settings.Templates.Task = "新模板：{{message}}"
	r.setConfig(live)

	_, again, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-2", "", "", res.DelegationID))
	if again.Status != "ok" || !again.Repinned {
		t.Fatalf("init --id after a card change = %+v", again)
	}
	if d, _ = er.store.Load(res.DelegationID); d.Pinned.Settings.Templates.Task != live.Settings.Templates.Task {
		t.Fatal("init --id did not record the new card")
	}

	_, third, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-3", "", "", res.DelegationID))
	if third.Status != "ok" || third.Repinned {
		t.Fatalf("init --id on an unchanged card = %+v", third)
	}
}

// A delegation recorded before cards were recorded gets one on init --id.
func TestEntryInitPinsAnOldDelegation(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")

	_, res, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-1", "", "", r.id))
	if res.Status != "ok" || !res.Repinned || res.Card != "account" {
		t.Fatalf("init --id of an unpinned delegation = %+v", res)
	}
	if d, _ := er.store.Load(r.id); d.Pinned == nil {
		t.Fatal("the old delegation has no card recorded")
	}
}

// Switching the source between the cloud card and the local file says
// 「配置来源：账号卡 → 本地文件」.
func TestCardChangesNamesTheSourceSwitchToTheLocalFile(t *testing.T) {
	base := validSettings()
	last := &PinnedCard{Settings: base, Source: "account"}
	cfg := &Config{Settings: base, Source: "account", ConfigSource: "local-file", LocalFile: "/repo/.open-agents/delegation.json"}
	got := CardChanges(last, cfg)
	if !slices.Contains(got, "配置来源：账号卡 → 本地文件") {
		t.Fatalf("switching to the local file: %q", got)
	}
	got = CardChanges(&PinnedCard{Settings: base, Source: "local-file"}, &Config{Settings: base, Source: "account"})
	if !slices.Contains(got, "配置来源：本地文件 → 账号卡") {
		t.Fatalf("switching back to the cloud card: %q", got)
	}
}
