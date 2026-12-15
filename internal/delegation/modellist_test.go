package delegation

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/devin"
)

func TestResolveSelectableModel(t *testing.T) {
	eng := devin.New()
	const base = "swe-2-1-"
	for _, tc := range []struct {
		model   string
		latest  bool
		options []string
		want    string
	}{
		{"medium", false, []string{"high", "low"}, "high"},
		{"low", false, []string{"max", "medium"}, "medium"},
		{"low", false, []string{"low", "high"}, ""},
		{"low", true, []string{"low", "medium", "high", "xhigh"}, "xhigh"},
		{"low", true, []string{"max-priority", "xhigh", "max", "low"}, "max"},
		{"max-priority", true, []string{"max-priority", "max"}, "max"},
		{"priority", false, []string{"high"}, "high"},
		{"max", true, []string{"max-priority", "max", "high"}, ""},
		{"flash-low", true, []string{"flash-high", "max"}, "flash-high"},
	} {
		row := RoleConfig{Model: base + tc.model, TrackLatest: tc.latest}
		list := ModelList{}
		for _, opt := range tc.options {
			list.Models = append(list.Models, base+opt)
		}
		change, refusal := resolveModel(eng, row, list)
		if refusal != "" || (tc.want == "") != (change == nil) || change != nil && change.To != base+tc.want {
			t.Fatalf("%+v: change=%+v refusal=%s", tc, change, refusal)
		}
	}
	for _, model := range []string{"swe-2-1-medium", "fusion-a-low"} {
		list := ModelList{Models: []string{"swe-2-1-flash-high", "fusion-a-high"}}
		if CheckModel(eng, model, list) == "" {
			t.Fatalf("must refuse %s", model)
		}
	}
}

type selectableFake struct{ *fakeEngine }

func (selectableFake) ProbesHostModels() bool { return true }

func (selectableFake) ModelFamily(id string) (string, int, bool, bool) {
	return devin.New().ModelFamily(id)
}

func TestSelectableHostModelLists(t *testing.T) {
	eng := selectableFake{newFakeEngine(t)}
	eng.models[""] = []string{"swe-2-1-high"}
	cfg := validConfig()
	cfg.Profiles = nil
	cfg.Settings = withSource(cfg.Settings, RoleImplementer, IdentityGlobal, "swe-2-1-medium")
	cfg.Settings = withSource(cfg.Settings, RoleCommander, IdentityHostLogin, "swe-2-1-medium")
	for _, role := range []string{RoleImplementer, RoleCommander} {
		list := (&ModelCache{}).List(context.Background(), eng, cfg, role, nil)
		change, refusal := resolveModel(eng, cfg.Settings.Roles[role], list)
		if list.Unverified || refusal != "" || change == nil || change.To != "swe-2-1-high" {
			t.Fatalf("%s: %+v %+v %s", role, list, change, refusal)
		}
	}
}

func TestRoundRefreshesSelectableModels(t *testing.T) {
	r := newRig(t)
	r.m.opt.Engines[r.eng.ID()] = selectableFake{r.eng}
	cfg := r.copyConfig()
	row := cfg.Settings.Roles[RoleImplementer]
	row.Model = "swe-2-1-medium"
	cfg.Settings.Roles[RoleImplementer] = row
	r.setConfig(cfg)
	r.eng.models[profileImplementer] = []string{"swe-2-1-high", "swe-2-1-low"}
	first := r.wait(r.submit(RoleImplementer, "first"))
	assertStatus(t, first, StatusCompleted)
	if first.ModelChange == nil || first.ModelChange.Text != "由 swe-2-1-medium 顶替为 swe-2-1-high（平台清单变化）" || first.Model == nil || *first.Model != "swe-2-1-high" {
		t.Fatalf("first: %+v", first)
	}
	row.TrackLatest = true
	cfg.Settings.Roles[RoleImplementer] = row
	r.setConfig(cfg)
	r.eng.models[profileImplementer] = []string{"swe-2-1-medium", "swe-2-1-max"}
	second := r.wait(r.submit(RoleImplementer, "second"))
	assertStatus(t, second, StatusCompleted)
	if second.ModelChange == nil || second.ModelChange.Text != "跟最新：swe-2-1-medium → swe-2-1-max" || second.Model == nil || *second.Model != "swe-2-1-max" {
		t.Fatalf("second: %+v", second)
	}
	d, err := r.store.Load(r.id)
	if err != nil || d.Pinned.Settings.Roles[RoleImplementer] != row {
		t.Fatalf("card changed: %+v, %v", d, err)
	}
	r.eng.listErr = errFakeList
	list := r.m.models.list(context.Background(), r.eng, cfg, RoleImplementer, nil, true)
	change, refusal := resolveModel(selectableFake{r.eng}, row, list)
	if !list.Unverified || len(list.Models) != 0 || change != nil || refusal != "" {
		t.Fatalf("unverified: %+v %+v %s", list, change, refusal)
	}
}

func TestCheckModel(t *testing.T) {
	eng := newFakeEngine(t)
	list := ModelList{Models: []string{"glm-x", "fake-big-9", "fake-small-9"}, Total: 3}
	cases := []struct {
		name       string
		configured string
		list       ModelList
		refused    bool
	}{
		{"清单里有", "glm-x", list, false},
		{"带上下文后缀", "glm-x[1m]", list, false},
		{"家族名", "big", list, false},
		{"家族名但清单里没有这个家族", "medium", list, true},
		{"清单里没有", "glm-9", list, true},
		{"大小写不同", "GLM-X", list, true},
		{"要不到清单不拒绝", "glm-9", ModelList{Unverified: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckModel(eng, tc.configured, tc.list)
			if !tc.refused {
				if got != "" {
					t.Fatalf("want no refusal, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.configured) || !strings.Contains(got, "glm-x") || !strings.Contains(got, "fake-big-9") {
				t.Fatalf("refusal %q must name the configured model and the list", got)
			}
		})
	}
}

func TestCheckModelListsAtMostFifty(t *testing.T) {
	eng := newFakeEngine(t)
	models := make([]string, 80)
	for i := range models {
		models[i] = "m" + strconv.Itoa(i)
	}
	got := CheckModel(eng, "none", ModelList{Models: models, Total: 80})
	if strings.Contains(got, "m79") || !strings.Contains(got, "m49") || !strings.Contains(got, "共 80 个") {
		t.Fatalf("got %q", got)
	}
}

func TestModelCacheAsksOncePerConfiguration(t *testing.T) {
	ctx := context.Background()
	eng := newFakeEngine(t)
	eng.models[profileImplementer] = []string{"glm-x"}
	eng.models[profileReviewer] = []string{"fake-big-9"}
	cache := &ModelCache{}
	cfg := validConfig()

	first := cache.List(ctx, eng, cfg, RoleImplementer, nil)
	second := cache.List(ctx, eng, cfg, RoleImplementer, nil)
	if first.Models[0] != "glm-x" || second.Total != 1 || eng.listCalls.Load() != 1 {
		t.Fatalf("first=%+v second=%+v calls=%d", first, second, eng.listCalls.Load())
	}
	// Another role is another list.
	cache.List(ctx, eng, cfg, RoleReviewer, nil)
	if eng.listCalls.Load() != 2 {
		t.Fatalf("calls = %d", eng.listCalls.Load())
	}

	// The same configuration read from another pull is the same list.
	again := validConfig()
	cache.List(ctx, eng, again, RoleImplementer, nil)
	if eng.listCalls.Load() != 2 {
		t.Fatalf("an identical config must not ask again, calls = %d", eng.listCalls.Load())
	}

	// A changed variable asks again.
	changed := validConfig()
	changed.Profiles[RoleImplementer].Env[fakeAPIKey] = "rotated-secret"
	cache.List(ctx, eng, changed, RoleImplementer, nil)
	if eng.listCalls.Load() != 3 {
		t.Fatalf("a rotated credential must ask again, calls = %d", eng.listCalls.Load())
	}
	// A changed model asks again.
	changed = validConfig()
	row := changed.Settings.Roles[RoleImplementer]
	row.Model = "glm-y"
	changed.Settings.Roles[RoleImplementer] = row
	cache.List(ctx, eng, changed, RoleImplementer, nil)
	if eng.listCalls.Load() != 4 {
		t.Fatalf("a changed model must ask again, calls = %d", eng.listCalls.Load())
	}
	// A changed template does not: it is not part of the role's identity.
	before := eng.listCalls.Load()
	fresh := &ModelCache{}
	base := validConfig()
	fresh.List(ctx, eng, base, RoleImplementer, nil)
	base.Settings.Templates.Task = "别的任务：{{message}}"
	fresh.List(ctx, eng, base, RoleImplementer, nil)
	if got := eng.listCalls.Load(); got != before+1 {
		t.Fatalf("a changed template must not ask again, calls = %d want %d", got, before+1)
	}
	// Going back to an earlier configuration asks again: the cache keeps the
	// last configuration of a role, not a history.
	cache.List(ctx, eng, cfg, RoleImplementer, nil)
	if got := eng.listCalls.Load(); got != before+2 {
		t.Fatalf("calls = %d want %d", got, before+2)
	}
}

func TestModelCacheKeepsAFailureOncePerConfiguration(t *testing.T) {
	ctx := context.Background()
	eng := newFakeEngine(t)
	eng.listErr = errFakeList
	cache := &ModelCache{}
	cfg := validConfig()

	list := cache.List(ctx, eng, cfg, RoleAcceptor, nil)
	if !list.Unverified || list.Note != ModelListUnavailable || list.Models != nil || list.Total != 0 {
		t.Fatalf("got %+v", list)
	}
	// Not a reason to refuse.
	if got := CheckModel(eng, "anything", list); got != "" {
		t.Fatalf("an unverified list must not refuse: %q", got)
	}
	cache.List(ctx, eng, cfg, RoleAcceptor, nil)
	if eng.listCalls.Load() != 1 {
		t.Fatalf("calls = %d, want one per configuration", eng.listCalls.Load())
	}
}

func TestModelCacheTreatsAnEmptyListAsNoList(t *testing.T) {
	eng := newFakeEngine(t)
	eng.models[profileImplementer] = []string{}
	list := (&ModelCache{}).List(context.Background(), eng, validConfig(), RoleImplementer, nil)
	if !list.Unverified || list.Note != ModelListUnavailable {
		t.Fatalf("got %+v", list)
	}
}

func TestModelCacheSurvivesACallerThatGoesAway(t *testing.T) {
	eng := newFakeEngine(t)
	eng.models[profileReviewer] = []string{"fake-big-9"}
	cache := &ModelCache{}
	ctx, cancel := context.WithCancel(context.Background())
	list := cache.List(ctx, eng, validConfig(), RoleReviewer, nil)
	cancel()
	if list.Unverified || eng.listCalls.Load() != 1 {
		t.Fatalf("got %+v calls=%d", list, eng.listCalls.Load())
	}
	// A cancelled context asks nothing.
	if got := cache.List(ctx, eng, validConfig(), RoleAcceptor, nil); !got.Unverified || eng.listCalls.Load() != 1 {
		t.Fatalf("got %+v calls=%d", got, eng.listCalls.Load())
	}
}

func TestModelCacheNeedsAProfile(t *testing.T) {
	eng := newFakeEngine(t)
	cfg := validConfig()
	delete(cfg.Profiles, RoleImplementer)
	list := (&ModelCache{}).List(context.Background(), eng, cfg, RoleImplementer, nil)
	if !list.Unverified || eng.listCalls.Load() != 0 {
		t.Fatalf("got %+v calls=%d", list, eng.listCalls.Load())
	}
	if _, ok := RoleKey(cfg, eng, RoleImplementer); ok {
		t.Fatal("a role without profile has no key")
	}
}

func TestModelCacheSortsAndCopies(t *testing.T) {
	eng := newFakeEngine(t)
	eng.models[profileImplementer] = []string{"z", "a", "m"}
	cache := &ModelCache{}
	list := cache.List(context.Background(), eng, validConfig(), RoleImplementer, nil)
	if strings.Join(list.Models, ",") != "a,m,z" {
		t.Fatalf("got %v", list.Models)
	}
	list.Models[0] = "changed"
	again := cache.List(context.Background(), eng, validConfig(), RoleImplementer, nil)
	if again.Models[0] != "a" || eng.models[profileImplementer][0] != "z" {
		t.Fatalf("a caller must not be able to change the cache or the source: %v", again.Models)
	}
}
