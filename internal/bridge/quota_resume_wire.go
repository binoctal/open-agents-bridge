package bridge

import (
	"path/filepath"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/logger"
)

// wireQuotaResume builds the ordinary sessions' quota auto-continue (ADR 0008
// §5). Its setting is kept in the bridge's config directory.
func (b *Bridge) wireQuotaResume() {
	b.quotaResume = newQuotaResumer(
		filepath.Join(config.ConfigDir(), "quota-resume.json"),
		b.sendQuotaResume,
		b.emitQuotaResumeState,
	)
}

// sendQuotaResume writes QuotaResumeText to the session through the same
// lane a user's prompt takes, so it queues behind anything still running.
func (b *Bridge) sendQuotaResume(sessionID string) {
	b.logInfo("[%s] Quota reset: continuing session %s", logger.ModSession, sessionID)
	b.enqueuePrompt(Message{
		Type: "session:send",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"machineId": b.config.MachineID,
			"content":   QuotaResumeText,
		},
		Timestamp: time.Now().UnixMilli(),
	}, b.handleSessionSend)
}

func (b *Bridge) emitQuotaResumeState(s QuotaResumeState) {
	payload := map[string]interface{}{
		"sessionId": s.SessionID,
		"machineId": b.config.MachineID,
		"enabled":   s.Enabled,
		"state":     s.State,
	}
	if !s.ResetAt.IsZero() {
		payload["resetAt"] = s.ResetAt.UnixMilli()
	}
	if !s.ResumeAt.IsZero() {
		payload["resumeAt"] = s.ResumeAt.UnixMilli()
	}
	b.sendMessage(Message{
		Type:      "session:quota_resume_state",
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleQuotaResume sets a session's auto-continue: {sessionId, enabled}.
// Without "enabled" it only reports the current state (a web page that
// opened after the box was ticked).
func (b *Bridge) handleQuotaResume(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}
	sessionID, _ := payload["sessionId"].(string)
	if sessionID == "" {
		return
	}
	enabled, set := payload["enabled"].(bool)
	if !set {
		b.emitQuotaResumeState(b.quotaResume.State(sessionID))
		return
	}
	b.quotaResume.Set(sessionID, enabled)
}

func sessionIDOf(msg Message) string {
	if payload, ok := msg.Payload.(map[string]interface{}); ok {
		id, _ := payload["sessionId"].(string)
		return id
	}
	return ""
}
