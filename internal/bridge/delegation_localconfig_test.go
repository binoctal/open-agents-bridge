package bridge

// delegation:local_config coverage (ADR 0019): wire error codes and
// correlation echoing, project/repository resolution, write refusal
// semantics, concurrent writes, the read timeout and log redaction.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/logger"
)

func failingLocalConfigPull(context.Context, string, ...string) (*delegation.Config, error) {
	return nil, errors.New("offline test cloud")
}

func localConfigTestBridge(store *delegation.Store, pull func(context.Context, string, ...string) (*delegation.Config, error)) *Bridge {
	return &Bridge{
		config:               &config.Config{ServerURL: "ws://127.0.0.1:1"},
		delegation:           &delegation.Manager{},
		delegationStore:      store,
		delegationPullConfig: pull,
	}
}

func writeBridgeLocalFile(t *testing.T, root, text string) string {
	t.Helper()
	path := delegation.LocalConfigPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func createLocalConfigRecord(t *testing.T, store *delegation.Store, id, project, sourceRepo string) {
	t.Helper()
	if err := store.Create(delegation.Delegation{ID: id, Project: project, SourceRepo: sourceRepo, Workspace: sourceRepo, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func askLocalConfig(t *testing.T, b *Bridge, payload map[string]any) delegationLocalConfigResult {
	t.Helper()
	b.handleDelegationLocalConfig(Message{Type: "delegation:local_config", Payload: payload, Timestamp: time.Now().UnixMilli()})
	return takeLocalConfigReply(t, b)
}

func takeLocalConfigReply(t *testing.T, b *Bridge) delegationLocalConfigResult {
	t.Helper()
	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineBuf = nil
	b.offlineMu.Unlock()
	if len(buffered) != 1 || buffered[0].Type != "delegation:local_config_result" {
		t.Fatalf("buffered %d messages, want one delegation:local_config_result: %+v", len(buffered), buffered)
	}
	blob, err := json.Marshal(buffered[0].Payload)
	if err != nil {
		t.Fatal(err)
	}
	var reply delegationLocalConfigResult
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatalf("the answer is not a local-config result: %v (%s)", err, blob)
	}
	return reply
}

func replyData(t *testing.T, reply delegationLocalConfigResult) map[string]any {
	t.Helper()
	data, ok := reply.Data.(map[string]any)
	if !ok {
		t.Fatalf("reply data is %T, want an object: %+v", reply.Data, reply)
	}
	return data
}

func localConfigPayload(action, project string) map[string]any {
	return map[string]any{"correlationId": "corr-local", "action": action, "project": project}
}

func TestDelegationLocalConfigWireErrorCodes(t *testing.T) {
	store := delegation.NewStore(t.TempDir())

	t.Run("missing payload still answers INTERNAL", func(t *testing.T) {
		b := localConfigTestBridge(store, failingLocalConfigPull)
		b.handleDelegationLocalConfig(Message{Type: "delegation:local_config", Timestamp: time.Now().UnixMilli()})
		reply := takeLocalConfigReply(t, b)
		if reply.OK || reply.Error != localConfigErrInternal {
			t.Fatalf("reply = %+v, want INTERNAL", reply)
		}
	})

	t.Run("missing correlation id is INTERNAL", func(t *testing.T) {
		b := localConfigTestBridge(store, failingLocalConfigPull)
		reply := askLocalConfig(t, b, map[string]any{"action": "read", "project": "acme/app"})
		if reply.OK || reply.Error != localConfigErrInternal || reply.CorrelationID != "" {
			t.Fatalf("reply = %+v, want INTERNAL with an empty correlation echo", reply)
		}
	})

	t.Run("delegation side off is no_delegation", func(t *testing.T) {
		b := localConfigTestBridge(store, failingLocalConfigPull)
		b.delegation = nil
		reply := askLocalConfig(t, b, localConfigPayload("read", "acme/app"))
		if reply.OK || reply.Error != localConfigErrNoDelegation || reply.CorrelationID != "corr-local" {
			t.Fatalf("reply = %+v, want no_delegation with the correlation echo", reply)
		}
	})

	t.Run("unknown action", func(t *testing.T) {
		b := localConfigTestBridge(store, failingLocalConfigPull)
		reply := askLocalConfig(t, b, localConfigPayload("remove", "acme/app"))
		if reply.OK || reply.Error != localConfigErrUnknownAction {
			t.Fatalf("reply = %+v, want unknown_action", reply)
		}
	})
}

func TestDelegationLocalConfigProjectResolution(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	root := t.TempDir()
	createLocalConfigRecord(t, store, "dl-aa0001", "acme/app", root)
	b := localConfigTestBridge(store, failingLocalConfigPull)

	t.Run("project label locates the one recorded root", func(t *testing.T) {
		reply := askLocalConfig(t, b, localConfigPayload("read", "acme/app"))
		if !reply.OK {
			t.Fatalf("reply = %+v, want ok", reply)
		}
		data := replyData(t, reply)
		if data["present"] != false || data["path"] != delegation.LocalConfigPath(root) {
			t.Fatalf("data = %+v, want the missing file of the recorded root", data)
		}
	})

	t.Run("zero matches are project_not_found", func(t *testing.T) {
		reply := askLocalConfig(t, b, localConfigPayload("read", "acme/missing"))
		if reply.OK || reply.Error != localConfigErrProjectNotFound {
			t.Fatalf("reply = %+v, want project_not_found", reply)
		}
	})

	t.Run("distinct roots of one label are ambiguous", func(t *testing.T) {
		other := t.TempDir()
		createLocalConfigRecord(t, store, "dl-aa0002", "acme/app", other)
		reply := askLocalConfig(t, b, localConfigPayload("read", "acme/app"))
		if reply.OK || reply.Error != localConfigErrAmbiguousProject {
			t.Fatalf("reply = %+v, want ambiguous_project", reply)
		}
		data := replyData(t, reply)
		candidates, ok := data["candidates"].([]any)
		if !ok || len(candidates) != 2 {
			t.Fatalf("candidates = %#v, want two", data["candidates"])
		}
		seen := map[string]bool{}
		for _, one := range candidates {
			path, ok := one.(string)
			if !ok || !filepath.IsAbs(path) {
				t.Fatalf("candidate %#v is not an absolute path", one)
			}
			seen[path] = true
		}
		if !seen[root] || !seen[other] {
			t.Fatalf("candidates %v do not name %q and %q", candidates, root, other)
		}
	})
}

func TestDelegationLocalConfigRepoPointsInsideARepository(t *testing.T) {
	root := t.TempDir()
	if err := exec.Command("git", "-C", root, "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	child := filepath.Join(root, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	writeBridgeLocalFile(t, root, `{"version":1,"roles":{"reviewer":{"model":"repo-model"}}}`)
	b := localConfigTestBridge(delegation.NewStore(t.TempDir()), failingLocalConfigPull)

	payload := localConfigPayload("read", "unused/label")
	payload["repo"] = child
	reply := askLocalConfig(t, b, payload)
	if !reply.OK {
		t.Fatalf("reply = %+v, want ok", reply)
	}
	data := replyData(t, reply)
	if data["present"] != true || data["valid"] != true || data["path"] != delegation.LocalConfigPath(root) {
		t.Fatalf("data = %+v, want the valid file at the repository root", data)
	}
	file, ok := data["file"].(map[string]any)
	if !ok {
		t.Fatalf("file = %#v, want the parsed object", data["file"])
	}
	roles, _ := file["roles"].(map[string]any)
	reviewer, _ := roles["reviewer"].(map[string]any)
	if reviewer["model"] != "repo-model" {
		t.Fatalf("file reviewer model = %#v", reviewer["model"])
	}
	if data["note"] != "cloud_unreachable" || data["effective"] != nil {
		t.Fatalf("offline read data = %+v, want no effective view and cloud_unreachable", data)
	}
}

func TestDelegationLocalConfigReadIsBoundedWhenPullBlocks(t *testing.T) {
	root := t.TempDir()
	writeBridgeLocalFile(t, root, `{"version":1}`)
	store := delegation.NewStore(t.TempDir())
	createLocalConfigRecord(t, store, "dl-aa0003", "acme/app", root)
	release := make(chan struct{})
	b := localConfigTestBridge(store, func(context.Context, string, ...string) (*delegation.Config, error) {
		<-release
		return nil, errors.New("released after the test")
	})
	previous := localConfigReadTimeout
	if previous > 8*time.Second {
		t.Fatalf("production read timeout %v exceeds eight seconds", previous)
	}
	localConfigReadTimeout = 30 * time.Millisecond
	t.Cleanup(func() { localConfigReadTimeout = previous })

	started := time.Now()
	reply := askLocalConfig(t, b, localConfigPayload("read", "acme/app"))
	elapsed := time.Since(started)
	close(release)

	if !reply.OK {
		t.Fatalf("reply = %+v, want ok with a degraded read", reply)
	}
	data := replyData(t, reply)
	if data["note"] != "cloud_unreachable" || data["effective"] != nil || data["present"] != true {
		t.Fatalf("data = %+v, want file plus cloud_unreachable", data)
	}
	if elapsed >= time.Second {
		t.Fatalf("read took %v though the pull blocked, want the configured sub-second test budget", elapsed)
	}
}

func localConfigWriteObject(model, template string) map[string]any {
	return map[string]any{
		"version": float64(1),
		"roles": map[string]any{
			"reviewer": map[string]any{"model": model},
		},
		"templates": map[string]any{"task": template + " {{message}}"},
	}
}

func localConfigWriteBridge(t *testing.T, root string) *Bridge {
	t.Helper()
	store := delegation.NewStore(t.TempDir())
	createLocalConfigRecord(t, store, "dl-aa0004", "acme/app", root)
	return localConfigTestBridge(store, failingLocalConfigPull)
}

func TestDelegationLocalConfigWriteValidReadsBackSameShape(t *testing.T) {
	root := t.TempDir()
	path := writeBridgeLocalFile(t, root, `{"version":1}`)
	b := localConfigWriteBridge(t, root)
	payload := localConfigPayload("write", "acme/app")
	payload["file"] = localConfigWriteObject("written-model", "写模板")

	reply := askLocalConfig(t, b, payload)
	if !reply.OK {
		t.Fatalf("reply = %+v, want ok", reply)
	}
	data := replyData(t, reply)
	if data["present"] != true || data["valid"] != true || data["file"] == nil || data["note"] != "cloud_unreachable" {
		t.Fatalf("successful write data = %+v, want the same shape as a read", data)
	}
	got, err := delegation.ReadLocalFile(root)
	if err != nil {
		t.Fatal(err)
	}
	if *got.Roles[delegation.RoleReviewer].Model != "written-model" || got.Templates == nil || *got.Templates.Task != "写模板 {{message}}" {
		t.Fatalf("read back mismatch: %+v", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode %o, want 644", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".delegation-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestDelegationLocalConfigWriteInvalidLeavesBytesUntouched(t *testing.T) {
	root := t.TempDir()
	path := writeBridgeLocalFile(t, root, `{"version":1,"roles":{"reviewer":{"model":"before"}}}`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b := localConfigWriteBridge(t, root)
	payload := localConfigPayload("write", "acme/app")
	payload["file"] = map[string]any{"version": float64(1), "implementerPermission": "SECRET-INVALID-VALUE"}

	reply := askLocalConfig(t, b, payload)
	if reply.OK || reply.Error != localConfigErrInvalidFile {
		t.Fatalf("reply = %+v, want invalid_file", reply)
	}
	data := replyData(t, reply)
	problem, ok := data["error"].(map[string]any)
	if !ok || problem["path"] != "implementerPermission" || !strings.Contains(problem["reason"].(string), "standard 或 readonly") {
		t.Fatalf("invalid problem = %#v", data["error"])
	}
	if strings.Contains(problem["reason"].(string), "SECRET-INVALID-VALUE") {
		t.Fatalf("the invalid reason echoes the value: %v", problem["reason"])
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("an invalid write changed the file's bytes")
	}
}

func TestDelegationLocalConfigWriteRequiresAnExistingRegularFile(t *testing.T) {
	t.Run("missing file is no_file and is not created", func(t *testing.T) {
		root := t.TempDir()
		b := localConfigWriteBridge(t, root)
		payload := localConfigPayload("write", "acme/app")
		payload["file"] = map[string]any{"version": float64(1)}
		reply := askLocalConfig(t, b, payload)
		if reply.OK || reply.Error != localConfigErrNoFile {
			t.Fatalf("reply = %+v, want no_file", reply)
		}
		if _, err := os.Stat(delegation.LocalConfigPath(root)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the missing file was created: stat err %v", err)
		}
	})

	t.Run("symlink is rejected as write_failed", func(t *testing.T) {
		targetRoot := t.TempDir()
		target := writeBridgeLocalFile(t, targetRoot, `{"version":1}`)
		root := t.TempDir()
		link := delegation.LocalConfigPath(root)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		b := localConfigWriteBridge(t, root)
		payload := localConfigPayload("write", "acme/app")
		payload["file"] = map[string]any{"version": float64(1)}
		reply := askLocalConfig(t, b, payload)
		if reply.OK || reply.Error != localConfigErrWriteFailed {
			t.Fatalf("reply = %+v, want write_failed", reply)
		}
	})
}

func TestDelegationLocalConfigConcurrentWritesAreSerializedAndValid(t *testing.T) {
	root := t.TempDir()
	writeBridgeLocalFile(t, root, `{"version":1}`)
	b := localConfigWriteBridge(t, root)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, model := range []string{"concurrent-a", "concurrent-b"} {
		wg.Add(1)
		go func(model string) {
			defer wg.Done()
			<-start
			payload := localConfigPayload("write", "acme/app")
			payload["correlationId"] = "corr-" + model
			payload["file"] = localConfigWriteObject(model, "并发 "+model)
			b.handleDelegationLocalConfig(Message{Type: "delegation:local_config", Payload: payload, Timestamp: time.Now().UnixMilli()})
		}(model)
	}
	close(start)
	wg.Wait()

	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineBuf = nil
	b.offlineMu.Unlock()
	if len(buffered) != 2 {
		t.Fatalf("buffered %d replies, want both concurrent writes answered", len(buffered))
	}
	for _, msg := range buffered {
		blob, err := json.Marshal(msg.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var reply delegationLocalConfigResult
		if err := json.Unmarshal(blob, &reply); err != nil {
			t.Fatal(err)
		}
		if !reply.OK {
			t.Fatalf("concurrent write %s failed: %+v", reply.CorrelationID, reply)
		}
	}
	blob, err := os.ReadFile(delegation.LocalConfigPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(blob) {
		t.Fatalf("final file is not valid JSON: %q", blob)
	}
	got, err := delegation.ReadLocalFile(root)
	if err != nil {
		t.Fatalf("final file does not pass strict parsing: %v", err)
	}
	model := *got.Roles[delegation.RoleReviewer].Model
	if model != "concurrent-a" && model != "concurrent-b" {
		t.Fatalf("final model %q is neither complete write", model)
	}
}

const localConfigLogMarker = "UNIQUE-LOCAL-CONFIG-MARKER-7f3d9a"

func TestDelegationLocalConfigMarkerNeverReachesBridgeLogs(t *testing.T) {
	root := t.TempDir()
	writeBridgeLocalFile(t, root, `{"version":1}`)
	configDir := t.TempDir()
	createLocalConfigRecord(t, delegation.NewStore(configDir), "dl-aa0005", "acme/app", root)
	home := t.TempDir()

	cmd := exec.Command(os.Args[0], "-test.run=^TestDelegationLocalConfigMarkerHelperProcess$")
	cmd.Env = append(os.Environ(),
		"LOCAL_CONFIG_MARKER_HELPER=1",
		"LOCAL_CONFIG_MARKER_CONFIG_DIR="+configDir,
		"LOCAL_CONFIG_MARKER_HOME="+home,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("marker helper failed: %v\n%s", err, output)
	}
	if strings.Contains(string(output), localConfigLogMarker) {
		t.Fatalf("the helper's console log contains the unique file value %q", localConfigLogMarker)
	}

	logPath := ""
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, "LOCAL_CONFIG_LOG_PATH=") {
			logPath = strings.TrimPrefix(line, "LOCAL_CONFIG_LOG_PATH=")
		}
	}
	if logPath == "" {
		t.Fatalf("the helper did not report its log path:\n%s", output)
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read bridge log: %v", err)
	}
	if strings.Contains(string(content), localConfigLogMarker) {
		t.Fatalf("the bridge log contains the unique file value %q", localConfigLogMarker)
	}
	if !strings.Contains(string(content), "action=write") || !strings.Contains(string(content), "result=ok") {
		t.Errorf("the sparse audit line is missing action/result: %s", content)
	}
}

// TestDelegationLocalConfigMarkerHelperProcess runs one real write in a
// separate test process so the global file logger it has to install cannot
// contaminate the rest of this package's tests. The parent process sets the
// environment below; without it this test is a no-op.
func TestDelegationLocalConfigMarkerHelperProcess(t *testing.T) {
	if os.Getenv("LOCAL_CONFIG_MARKER_HELPER") != "1" {
		return
	}
	if err := os.Setenv("HOME", os.Getenv("LOCAL_CONFIG_MARKER_HOME")); err != nil {
		t.Fatal(err)
	}
	log, err := logger.New()
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	defer log.Close()
	log.SetLevel("debug")

	store := delegation.NewStore(os.Getenv("LOCAL_CONFIG_MARKER_CONFIG_DIR"))
	b := localConfigTestBridge(store, failingLocalConfigPull)
	payload := localConfigPayload("write", "acme/app")
	payload["file"] = localConfigWriteObject("log-model", localConfigLogMarker)
	b.handleMessage(Message{Type: "delegation:local_config", Payload: payload, Timestamp: time.Now().UnixMilli()})
	deadline := time.Now().Add(time.Second)
	for {
		b.offlineMu.Lock()
		ready := len(b.offlineBuf) != 0
		b.offlineMu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the dispatched write did not answer within one second")
		}
		time.Sleep(time.Millisecond)
	}
	reply := takeLocalConfigReply(t, b)
	if !reply.OK {
		t.Fatalf("reply = %+v, want ok", reply)
	}
	fmt.Println("LOCAL_CONFIG_LOG_PATH=" + log.Path())
}
