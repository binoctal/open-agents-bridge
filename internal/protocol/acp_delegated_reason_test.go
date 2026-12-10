package protocol

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// What goes back to an engine, and what a command of it starts with. The git
// hook defence is a thing of delegated sessions alone (tasks 2.5 and 4.4); a
// denied command reads the reason in its output, and a denied call that is not
// a command gets its own refusal and nothing more (task 4.5).

// Spec「执行者的权限边界」(the git hook defence of design D11): a session the
// cloud can see starts its commands from the environment it was given, plus
// whatever the engine adds. The entries of the defence are put after those of
// a delegated session alone.
func TestOrdinaryTerminalCarriesNoHookDefence(t *testing.T) {
	a, msgs, replies := newDelegatedAdapter(t, false, "accept-edits")
	a.terminalEnv = []string{"PATH=" + os.Getenv("PATH")}
	run := func(added []interface{}) string {
		t.Helper()
		frame := terminalCreateFrame(`echo "${GIT_CONFIG_COUNT:-none}"`)
		frame["params"].(map[string]interface{})["env"] = added
		a.handleMessage(frame)
		select {
		case m := <-msgs:
			t.Fatalf("a command of an ordinary session in accept-edits was gated: %v", m.Type)
		case <-time.After(300 * time.Millisecond):
		}
		id := readReply(t, replies)["result"].(map[string]interface{})["terminalId"].(string)
		done := waitTerminalDone(t, a, id)
		if done.exitCode != 0 {
			t.Fatalf("exit=%d output=%q", done.exitCode, done.output)
		}
		return strings.TrimSpace(done.output)
	}

	if got := run(nil); got != "none" {
		t.Errorf("the command saw %q, want no defence entry", got)
	}
	// What the engine adds stands as it is: nothing is put after it here.
	added := []interface{}{map[string]interface{}{"name": "GIT_CONFIG_COUNT", "value": "3"}}
	if got := run(added); got != "3" {
		t.Errorf("the command saw %q, want the engine's own 3", got)
	}
}

// A denial that names no reason still ends the command with a line the engine
// reads and the code of a command that was not executable.
func TestDelegatedTerminalDenialWithoutReason(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(terminalCreateFrame("git commit -m x"))
	id := (<-msgs).Content.(PermissionRequest).ID.(string)
	if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{
		ID:       id,
		OptionID: "reject_once",
	}}); err != nil {
		t.Fatalf("send permission response: %v", err)
	}
	done := waitTerminalDone(t, a, id)
	if done.exitCode != 126 || done.output != "Command rejected by user" {
		t.Errorf("denied without a reason: exit=%d output=%q", done.exitCode, done.output)
	}
}

// A call that is not a command is denied on the engine's own request. The
// reply names the option chosen and nothing else: the protocol has no place
// for a reason there, so the reason stays in the result and the record
// (task 4.5, a limit of the adapter).
func TestDelegatedNonCommandDenialCarriesOnlyTheOption(t *testing.T) {
	a, msgs, replies := newDelegatedAdapter(t, true, "default")

	a.handleMessage(permissionFrame(
		map[string]interface{}{
			"toolCallId": "tc9",
			"title":      "Edit src/a.ts",
			"kind":       "edit",
			"name":       "Edit",
			"rawInput":   map[string]interface{}{"file_path": "/w/src/a.ts"},
		},
		[]interface{}{
			map[string]interface{}{"optionId": "reject", "name": "No", "kind": "reject_once"},
			map[string]interface{}{"optionId": "allow-once", "name": "Yes", "kind": "allow_once"},
		}))
	req := (<-msgs).Content.(PermissionRequest)
	const reason = "每次改动都要经本机策略"
	if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{
		ID:       req.ID,
		OptionID: "reject",
		Reason:   reason,
	}}); err != nil {
		t.Fatalf("send permission response: %v", err)
	}

	reply := readReply(t, replies)
	if reply["id"] != float64(11) {
		t.Fatalf("reply id = %v, want the request's", reply["id"])
	}
	want := map[string]interface{}{"outcome": map[string]interface{}{"optionId": "reject", "outcome": "selected"}}
	if !reflect.DeepEqual(reply["result"], want) {
		t.Errorf("reply result = %v, want %v", reply["result"], want)
	}
	if len(reply) != 3 {
		t.Errorf("reply = %v, want jsonrpc, id and result alone", reply)
	}
	raw, _ := json.Marshal(reply)
	if strings.Contains(string(raw), "本机策略") {
		t.Errorf("the reason reached the engine: %s", raw)
	}
}

// devin acp names a shell command only in the toolCall's own _meta; the
// request must reach the policy as an execute call carrying that command.
func TestPermissionRequestReadsDevinEditableCommand(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(permissionFrame(
		map[string]interface{}{
			"toolCallId": "exec:0#abc",
			"_meta": map[string]interface{}{
				"cognition.ai/editableCommand": "npm test",
				"cognition.ai/permissionRule":  "Exec(npm test)",
			},
		},
		[]interface{}{
			map[string]interface{}{"optionId": "allow_once", "name": "Allow", "kind": "allow_once"},
		}))
	req := (<-msgs).Content.(PermissionRequest)
	if req.Kind != "execute" {
		t.Fatalf("kind = %q, want execute", req.Kind)
	}
	if got, _ := req.ToolInput["command"].(string); got != "npm test" {
		t.Fatalf("command = %q, want npm test", got)
	}
}
