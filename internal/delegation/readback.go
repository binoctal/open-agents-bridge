package delegation

import (
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// CheckReadBackModel compares the model a session reported for itself with
// the configured one. They agree by the adapter's rule: equal after trimming
// and without a context suffix, or a family name answered by a model of that
// family.
//
// They also agree when the engine reports a slot of its own instead of a
// model (engine.ModelReport) while a model name was configured: a slot cannot
// be compared with a model name. The model is then the one the bridge
// launched the session with, which CheckLaunchEnv verified before the start.
// A slot answered by another slot, a report of nothing, or another model is
// a refusal, which states both values: a session about to run under another
// model must not receive the task.
func CheckReadBackModel(eng engine.Engine, configured, reported string) string {
	if eng.ModelMatches(configured, reported) {
		return ""
	}
	if reports, ok := eng.(engine.ModelReport); ok && reported != "" &&
		reports.ModelIn(reported) == "" && reports.ModelIn(configured) != "" {
		return ""
	}
	return "会话报出的模型与配置的不一致：配置的是「" + configured + "」，会话报出的是「" + reported +
		"」。这个会话不会收到任务内容"
}

// SessionModel is the model a round says it ran on: the model the session
// reported for itself or, when the engine reports a slot of its own instead
// of a model, the model the bridge launched the session with.
//
// Once a round has started, a model that changes mid-round is not a refusal:
// the result then carries what the session reports.
func SessionModel(eng engine.Engine, launched, reported string) string {
	if reports, ok := eng.(engine.ModelReport); ok && reported != "" && reports.ModelIn(reported) == "" {
		return launched
	}
	return reported
}
