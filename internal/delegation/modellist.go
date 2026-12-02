package delegation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// ModelListUnavailable is the note of a role whose platform gave no list.
const ModelListUnavailable = "这个平台不提供模型清单"

// ModelListLocalSource is the note of a role whose platform is named by a
// local config source: no list is asked for.
const ModelListLocalSource = "这个角色用本机配置，不查模型清单"

// modelListTimeout bounds one request for a list; the adapter's own limit is
// shorter, this is the backstop.
const modelListTimeout = 8 * time.Second

// ModelList is what the platform of a role offers, as far as it could be
// obtained. An Unverified list is no reason to refuse a round: the read-back
// and the probe remain the guards.
type ModelList struct {
	Models []string
	Total  int
	// Unverified is true when no list could be obtained.
	Unverified bool
	Note       string
}

// ModelCache keeps the model lists of one bridge run in memory. A list lives
// as long as the role's configuration it was asked for: any change of the
// profile's variables, the model or the engine asks again.
type ModelCache struct {
	mu    sync.Mutex
	lists map[string]cachedList
}

type cachedList struct {
	key  string
	list ModelList
}

// RoleKey hashes what decides a role's identity and model: the role, its row
// and the profile it selected. ok is false when the role has no profile.
func RoleKey(cfg *Config, eng engine.Engine, role string) (string, bool) {
	row, ok := cfg.Settings.Role(role)
	if !ok {
		return "", false
	}
	var p Profile
	source := ""
	if IsLocalSource(row.Identity.Kind) {
		// A local source: its identity is the source and the project.
		source = row.Identity.Kind + ":" + cfg.Project
	} else if p, ok = cfg.Profile(role); !ok {
		return "", false
	}
	blob, err := json.Marshal(struct {
		Role    string
		Engine  string
		Model   string
		Profile Profile
		Source  string `json:",omitempty"`
	}{role, row.Engine, row.Model, p, source})
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:]), true
}

// List returns the model list of a role. The request goes out once per role
// and configuration; it is not cut short when the caller goes away, so a
// disconnect cannot leave a failed list cached.
func (c *ModelCache) List(ctx context.Context, eng engine.Engine, cfg *Config, role string, transport http.RoundTripper) ModelList {
	if ctx.Err() != nil {
		return ModelList{Unverified: true, Note: ModelListUnavailable}
	}
	key, ok := RoleKey(cfg, eng, role)
	if !ok {
		return ModelList{Unverified: true, Note: "这个角色还没有选身份档案"}
	}
	if row, _ := cfg.Settings.Role(role); IsLocalSource(row.Identity.Kind) {
		// The platform of a local source is in files of this machine; the
		// bridge does not ask it for a list.
		return ModelList{Unverified: true, Note: ModelListLocalSource}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hit, ok := c.lists[role]; ok && hit.key == key {
		return hit.list.copy()
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelListTimeout)
	defer cancel()
	list := fetchModelList(fetchCtx, eng, cfg, role, transport)
	if c.lists == nil {
		c.lists = map[string]cachedList{}
	}
	c.lists[role] = cachedList{key: key, list: list}
	return list.copy()
}

// copy returns the list with a slice of its own: a caller cannot change what
// is cached for the next one.
func (l ModelList) copy() ModelList {
	l.Models = append([]string(nil), l.Models...)
	return l
}

// fetchModelList asks the adapter for the list and shapes the answer.
func fetchModelList(ctx context.Context, eng engine.Engine, cfg *Config, role string, transport http.RoundTripper) ModelList {
	p, _ := cfg.Profile(role)
	models, err := eng.ListModels(ctx, engineProfile(p), transport)
	if err != nil || len(models) == 0 {
		// An empty list proves nothing about any model name.
		return ModelList{Unverified: true, Note: ModelListUnavailable}
	}
	models = append([]string(nil), models...)
	sort.Strings(models)
	return ModelList{Models: models, Total: len(models)}
}

// CheckModel says whether the configured model is one the platform offers.
// It returns "" when the model may start — it is on the list, or there is no
// list to check against — and else the refusal, which names the configured
// model and what the platform has instead.
func CheckModel(eng engine.Engine, configured string, list ModelList) string {
	// No configured model: the role follows its config, nothing to check.
	if list.Unverified || configured == "" {
		return ""
	}
	for _, id := range list.Models {
		if eng.ModelMatches(configured, id) {
			return ""
		}
	}
	message := "配置的模型「" + configured + "」不在这个平台的模型清单里。清单里有：" +
		strings.Join(head(list.Models, MaxModelsListed), "、")
	if list.Total > MaxModelsListed {
		message += " 等共 " + strconv.Itoa(list.Total) + " 个"
	}
	return message + "。请到网页的「委托」页改成其中一个"
}

// head returns at most n items.
func head(items []string, n int) []string {
	if len(items) <= n {
		return items
	}
	return items[:n]
}
