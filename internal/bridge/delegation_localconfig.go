package bridge

// delegation:local_config (ADR 0019): the cloud page asks an online bridge
// to read or replace the repository-local delegation file. The bridge only
// answers when asked; nothing about the file is uploaded on its own.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// localConfigReadTimeout bounds the read half of one command inside the
// contract's eight-second answer budget; the half-second margin is the
// scheduling and encoding time after the cloud wait itself stops. The
// effective view needs the cloud card; when that half cannot be obtained in
// time the answer still carries the valid local file and says
// cloud_unreachable.
var localConfigReadTimeout = 7500 * time.Millisecond

// Fixed wire error codes of delegation:local_config_result. They are strings
// by contract: the API relays the answer without interpreting the failure.
const (
	localConfigErrInternal         = "INTERNAL"
	localConfigErrNoDelegation     = "no_delegation"
	localConfigErrUnknownAction    = "unknown_action"
	localConfigErrProjectNotFound  = "project_not_found"
	localConfigErrAmbiguousProject = "ambiguous_project"
	localConfigErrNoFile           = "no_file"
	localConfigErrInvalidFile      = "invalid_file"
	localConfigErrWriteFailed      = "write_failed"
)

// delegationLocalConfigResult is the answer frame. As with delegation:query,
// every ask gets an answer: ok plus data, or ok:false plus one fixed error
// code; correlationId is echoed verbatim.
type delegationLocalConfigResult struct {
	CorrelationID string `json:"correlationId"`
	Action        string `json:"action"`
	OK            bool   `json:"ok"`
	Error         string `json:"error,omitempty"`
	Data          any    `json:"data,omitempty"`
}

// handleDelegationLocalConfig serves one server-relayed local-config ask.
// It runs on its own goroutine (see the dispatch case): the effective view
// can wait on the cloud card, and the read loop keeps serving everything
// else meanwhile.
func (b *Bridge) handleDelegationLocalConfig(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	result := delegationLocalConfigResult{}
	if payload == nil {
		result.Error = localConfigErrInternal
		b.sendDelegationLocalConfigResult(result)
		return
	}
	correlationID, _ := payload["correlationId"].(string)
	action, _ := payload["action"].(string)
	project, _ := payload["project"].(string)
	repo, _ := payload["repo"].(string)
	result.CorrelationID = correlationID
	result.Action = action

	path := ""
	if correlationID == "" {
		result.Error = localConfigErrInternal
	} else {
		var data any
		data, result.Error, path = b.serveDelegationLocalConfig(action, project, repo, payload)
		result.OK = result.Error == ""
		result.Data = data
	}
	b.sendDelegationLocalConfigResult(result)
	b.logInfo("[%s] local config action=%s project=%s path=%s result=%s",
		modDelegation, action, project, path, localConfigOutcome(result))
}

func localConfigOutcome(result delegationLocalConfigResult) string {
	if result.OK {
		return "ok"
	}
	return result.Error
}

func (b *Bridge) sendDelegationLocalConfigResult(result delegationLocalConfigResult) {
	if err := b.sendMessage(Message{
		Type:      "delegation:local_config_result",
		Payload:   result,
		Timestamp: time.Now().UnixMilli(),
	}); err != nil {
		b.logWarn("[%s] The answer to delegation:local_config %s could not be sent: %v",
			modDelegation, result.CorrelationID, err)
	}
}

// serveDelegationLocalConfig validates and runs the ask after the wire-level
// correlation id has been accepted. It returns the answer data, the fixed
// error code (empty on success), and the repository file path for the sparse
// audit log line.
func (b *Bridge) serveDelegationLocalConfig(action, project, repo string, payload map[string]interface{}) (any, string, string) {
	if b.delegation == nil || b.delegationStore == nil || b.delegationPullConfig == nil {
		return nil, localConfigErrNoDelegation, ""
	}
	if action != "read" && action != "write" {
		return nil, localConfigErrUnknownAction, ""
	}

	root, candidates := b.resolveLocalConfigRoot(project, repo)
	if root == "" {
		if len(candidates) > 1 {
			return map[string]any{"candidates": candidates}, localConfigErrAmbiguousProject, ""
		}
		return nil, localConfigErrProjectNotFound, ""
	}
	path := delegation.LocalConfigPath(root)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}

	if action == "read" {
		return b.readDelegationLocalConfig(project, root), "", path
	}
	return b.writeDelegationLocalConfig(project, root, payload, path)
}

// resolveLocalConfigRoot locates the one source repository root a project
// label means on this machine. An explicit repo is traced with the same
// worktree-aware root lookup as the local command. Otherwise the bridge's
// delegation records are scanned: repeated records of one root are one
// candidate; distinct roots of the same label are ambiguous.
func (b *Bridge) resolveLocalConfigRoot(project, repo string) (string, []string) {
	if repo != "" {
		return cleanLocalConfigRoot(delegation.LocalConfigRepoRoot(repo)), nil
	}
	list, err := b.delegationStore.List()
	if err != nil {
		if len(list) == 0 {
			return "", nil
		}
		b.logDebug("[%s] Delegation store list incomplete while resolving a local config root: %v", modDelegation, err)
	}
	seen := map[string]bool{}
	var candidates []string
	for _, d := range list {
		if d.SourceRepo == "" {
			continue
		}
		label := d.Project
		if label == "" {
			label = workspace.ProjectNameForWorkDir(d.SourceRepo)
		}
		if label != project {
			continue
		}
		root := cleanLocalConfigRoot(delegation.LocalConfigSourceRoot(d.SourceRepo))
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		candidates = append(candidates, root)
	}
	sort.Strings(candidates)
	if len(candidates) == 1 {
		return candidates[0], candidates
	}
	return "", candidates
}

func cleanLocalConfigRoot(root string) string {
	if root == "" {
		return ""
	}
	if abs, err := filepath.Abs(root); err == nil {
		return abs
	}
	return filepath.Clean(root)
}

func (b *Bridge) readDelegationLocalConfig(project, root string) any {
	ctx, cancel := context.WithTimeout(context.Background(), localConfigReadTimeout)
	defer cancel()
	return delegation.ReadLocalConfigForRemote(ctx, b.delegationPullConfig, project, root)
}

// writeDelegationLocalConfig validates the requested file through the same
// strict parser as disk reads, replaces an existing regular file atomically,
// and answers with a fresh read while the per-root write lock is still held.
func (b *Bridge) writeDelegationLocalConfig(project, root string, payload map[string]interface{}, path string) (any, string, string) {
	blob, err := json.Marshal(payload["file"])
	if err != nil {
		return localConfigInvalidData(path, &delegation.LocalConfigErrorData{Path: "file", Reason: "file 必须是可序列化的 JSON 对象"}), localConfigErrInvalidFile, path
	}

	unlock := b.lockLocalConfigWrite(root)
	defer unlock()
	_, invalid, err := delegation.WriteLocalConfigBlob(root, blob)
	switch {
	case invalid != nil:
		return localConfigInvalidData(path, invalid), localConfigErrInvalidFile, path
	case errors.Is(err, delegation.ErrLocalConfigNoFile):
		return map[string]any{"present": false, "path": path, "valid": false}, localConfigErrNoFile, path
	case errors.Is(err, delegation.ErrLocalConfigNotRegular):
		return map[string]any{
			"present": true, "path": path, "valid": false,
			"error": &delegation.LocalConfigErrorData{Path: "file", Reason: delegation.ErrLocalConfigNotRegular.Error()},
		}, localConfigErrWriteFailed, path
	case err != nil:
		return map[string]any{
			"present": true, "path": path, "valid": false,
			"error": &delegation.LocalConfigErrorData{Path: "file", Reason: "写本地委托配置文件失败"},
		}, localConfigErrWriteFailed, path
	}
	return b.readDelegationLocalConfig(project, root), "", path
}

func localConfigInvalidData(path string, problem *delegation.LocalConfigErrorData) map[string]any {
	present := true
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		present = false
	}
	return map[string]any{"present": present, "path": path, "valid": false, "error": problem}
}

// lockLocalConfigWrite takes the write mutex of one repository root. Writes
// of different roots remain parallel; writes of one root cannot interleave
// even when two cloud commands arrive together.
func (b *Bridge) lockLocalConfigWrite(root string) func() {
	b.localConfigWriteLocksMu.Lock()
	if b.localConfigWriteLocks == nil {
		b.localConfigWriteLocks = map[string]*sync.Mutex{}
	}
	lock := b.localConfigWriteLocks[root]
	if lock == nil {
		lock = &sync.Mutex{}
		b.localConfigWriteLocks[root] = lock
	}
	b.localConfigWriteLocksMu.Unlock()
	lock.Lock()
	return lock.Unlock
}
