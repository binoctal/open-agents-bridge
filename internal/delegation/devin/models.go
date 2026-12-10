package devin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	// `devin models list` names 1151 models, but a `devin acp` session can be
	// set to 161 of them: a model outside that set is silently replaced by
	// the default. The session's own list is what a role can really run.
	if e.runSelectable != nil {
		models, err := e.runSelectable(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errModelsUnavailable, err)
		}
		return models, nil
	}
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

// probeACPModels starts `devin acp`, opens a session and returns the values of
// the session's "model" config option: the models the session can be set to.
func probeACPModels(ctx context.Context) ([]string, error) {
	path, err := exec.LookPath("devin")
	if err != nil {
		return nil, errors.New("devin is not installed")
	}
	cmd := exec.CommandContext(ctx, path, "acp")
	cmd.Dir = os.TempDir()
	// The probe must not be pinned to a model, and must not inherit a mode.
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !isTainted(envName(kv)) {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	send := func(id int, method string, params map[string]any) error {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		_, err := in.Write(append(b, '\n'))
		return err
	}
	rd := bufio.NewReaderSize(out, 1<<20)
	reply := func(id int) (map[string]any, error) {
		for {
			line, err := rd.ReadBytes('\n')
			if err != nil {
				return nil, err
			}
			var m map[string]any
			if json.Unmarshal(line, &m) != nil {
				continue
			}
			if _, isCall := m["method"]; isCall {
				continue
			}
			if got, _ := m["id"].(float64); int(got) == id {
				return m, nil
			}
		}
	}
	if err := send(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		return nil, err
	}
	if _, err := reply(1); err != nil {
		return nil, err
	}
	if err := send(2, "session/new", map[string]any{"cwd": os.TempDir(), "mcpServers": []any{}}); err != nil {
		return nil, err
	}
	m, err := reply(2)
	if err != nil {
		return nil, err
	}
	return parseModelOption(m)
}

// parseModelOption reads the values of the "model" config option out of a
// session/new reply.
func parseModelOption(reply map[string]any) ([]string, error) {
	result, _ := reply["result"].(map[string]any)
	opts, _ := result["configOptions"].([]any)
	for _, o := range opts {
		opt, _ := o.(map[string]any)
		if opt["id"] != "model" {
			continue
		}
		var out []string
		seen := map[string]bool{}
		values, _ := opt["options"].([]any)
		for _, v := range values {
			item, _ := v.(map[string]any)
			id, _ := item["value"].(string)
			id = strings.TrimSpace(id)
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		if len(out) == 0 {
			return nil, errors.New("the session lists no models")
		}
		return out, nil
	}
	return nil, errors.New("the session has no model option")
}
