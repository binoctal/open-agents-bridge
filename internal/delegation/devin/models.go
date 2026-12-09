package devin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// modelsTimeout bounds one `devin models list`.
const modelsTimeout = 8 * time.Second

// errModelsUnavailable marks a list that could not be obtained.
var errModelsUnavailable = errors.New("devin model list unavailable")

// listModels runs `devin models list --format json` and returns the model ids
// of every variant, in the order Devin gives them.
func (e *Engine) listModels(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, modelsTimeout)
	defer cancel()
	run := e.runModels
	if run == nil {
		run = runDevinModels
	}
	out, err := run(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errModelsUnavailable, err)
	}
	models, err := parseModels(out)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errModelsUnavailable, err)
	}
	return models, nil
}

func runDevinModels(ctx context.Context) ([]byte, error) {
	path, err := exec.LookPath("devin")
	if err != nil {
		return nil, errors.New("devin is not installed")
	}
	return exec.CommandContext(ctx, path, "models", "list", "--format", "json").Output()
}

// parseModels reads the families→variants document of `devin models list`.
func parseModels(data []byte) ([]string, error) {
	var doc struct {
		Families []struct {
			Variants []struct {
				ModelUID string `json:"model_uid"`
			} `json:"variants"`
		} `json:"families"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("the model list is not JSON")
	}
	var out []string
	seen := map[string]bool{}
	for _, f := range doc.Families {
		for _, v := range f.Variants {
			id := strings.TrimSpace(v.ModelUID)
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the model list is empty")
	}
	return out, nil
}
