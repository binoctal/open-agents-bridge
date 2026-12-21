package bridge

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/notify"
	"github.com/binoctal/open-agents-bridge/internal/updater"
)

// Registration handshake (orchestration-parity rule 8): right after the WS
// connection is established the bridge reports what it actually holds —
// its version, whether its API callbacks can reach the orchestrator, and
// whether E2EE keys are loaded — so a mismatch surfaces at connect time
// instead of as a silently dropped task result later.
//
// Every step is best-effort: an old server that has never heard of
// bridge:capability_report just ignores the message, and a report that
// cannot be sent must never take the connection down with it.

// Probe outcome classification. The strings are a wire contract, mirrored
// by evaluateHandshake in apps/api/src/realtime/room.ts — change both or
// neither.
const (
	probeOK                = "ok"
	probeReachableAuthFail = "reachable_auth_failed"
	probeUnreachable       = "unreachable"
)

// probeTimeout is deliberately short: the probe rides along every
// (re)connect, so it must never hold the report hostage for long.
const probeTimeout = 5 * time.Second

// capabilityReportRetries bounds resend attempts after a send failure —
// the report is opportunistic, not transactional.
const capabilityReportRetries = 3

// apiBaseURL derives the HTTP base from the configured WebSocket URL
// (same conversion updateLastSeen uses, kept as one helper for the
// handshake path).
func apiBaseURL(serverURL string) string {
	if strings.HasPrefix(serverURL, "wss://") {
		return "https://" + strings.TrimPrefix(serverURL, "wss://")
	}
	if strings.HasPrefix(serverURL, "ws://") {
		return "http://" + strings.TrimPrefix(serverURL, "ws://")
	}
	return serverURL
}

// classifyCallbackProbe hits a machine-token-authenticated API route and
// reduces the outcome to the three-state conclusion the handshake spec
// defines. A dedicated client keeps the transport error (unreachable)
// distinguishable from an HTTP error status (reachable but rejected) —
// the shared api.Client collapses both into one error type.
func classifyCallbackProbe(client *http.Client, apiURL, machineToken string) (result, detail string) {
	url := strings.TrimRight(apiURL, "/") + "/api/bridge/permission-rules"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return probeUnreachable, fmt.Sprintf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+machineToken)

	resp, err := client.Do(req)
	if err != nil {
		return probeUnreachable, err.Error()
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return probeReachableAuthFail, fmt.Sprintf("HTTP %d from %s", resp.StatusCode, url)
	}
	// Any other status still proves the route is reachable and the token
	// was accepted — judging payload details here would make the probe
	// flappy for no scheduling value.
	return probeOK, fmt.Sprintf("HTTP %d", resp.StatusCode)
}

// buildCapabilityReport assembles the wire payload. Pure so tests can pin
// the field set without a live connection.
func buildCapabilityReport(version, probeResult, probeDetail string, e2ee bool) map[string]interface{} {
	return map[string]interface{}{
		"version":       version,
		"callbackProbe": probeResult,
		"e2ee":          e2ee,
		"detail":        probeDetail,
		// sessionSpec: bridge understands session:spec_update and reports
		// session:status (session-spec-status protocol, version 1).
		"sessionSpec": 1,
		// localComposePreview: bridge claims localPreviews items off the
		// deploy poll and composes session stacks up/stop locally
		// (local-compose-preview, version 1). The API gates creation on this
		// key so an old bridge's rows can never hang pending forever.
		"localComposePreview": 1,
		// delegation: this bridge offers local delegation — the `delegate`
		// subcommands and the local entry they talk to (delegation-local-entry,
		// version 1). A bridge without the key cannot run a delegation, and
		// the local entry reports that instead of failing late.
		"delegation": 1,
		// delegation_remote: this bridge accepts delegation:command over the
		// server WebSocket, i.e. the online-steering entry
		// (add-delegation-online-steering, version 1). Separate key on
		// purpose: `delegation` says the local entry exists, this one says
		// the remote entry is wired. The API refuses steering for a bridge
		// without the key (BRIDGE_UPGRADE_REQUIRED) because an old bridge
		// silently ignores unknown message types — refusing beats a 10s hang.
		"delegation_remote": 1,
		// delegationEngines: the engines this bridge can run a delegation
		// on, by the id the saved settings name
		// (add-delegation-engine-choice-and-machine-probe, version 1).
		// Sorted, so a report is byte-stable across runs. v1 has one
		// engine; the key is what makes the web's engine dropdown real —
		// a second engine appears here the day its launcher lands.
		"delegationEngines": delegationEngineIDs(),
		// delegation_query: this bridge answers delegation:query — the
		// on-demand stats/spans/attention ask of ADR 0016 (version 1).
		// The API gates the ask on this key, because an old bridge
		// silently ignores unknown message types and the page would hang.
		"delegation_query": 1,
		// delegation_local_config: this bridge answers
		// delegation:local_config — the read/write command channel of the
		// repository-local delegation file (ADR 0019, version 1). Same gate
		// posture as delegation_query: an old bridge silently ignores unknown
		// message types, so the API refuses early instead of hanging for 10s.
		"delegation_local_config": 1,
		// os: host operating system (runtime.GOOS) so the web machine
		// insights can group by real platform instead of guessing from
		// user-chosen machine names.
		"os": runtime.GOOS,
	}
}

// e2eeActive reports whether both key halves are loaded; only then can
// outbound frames actually be encrypted.
func (b *Bridge) e2eeActive() bool {
	b.mu.Lock()
	kp := b.keyPair
	wpk := b.webPubKey
	b.mu.Unlock()
	return kp != nil && wpk != nil
}

// sendCapabilityReport probes the API and delivers the capability report.
// Called as a goroutine after every successful (re)connect: async by
// contract, so neither the probe timeout nor a failed send may block or
// break the connection loop.
func (b *Bridge) sendCapabilityReport() {
	client := &http.Client{Timeout: probeTimeout}
	probeResult, probeDetail := classifyCallbackProbe(client, apiBaseURL(b.config.ServerURL), b.config.MachineToken)

	report := buildCapabilityReport(updater.Version, probeResult, probeDetail, b.e2eeActive())

	b.deliverCapabilityReport(report, probeResult, func(msg Message) error {
		return b.sendMessage(msg)
	})
}

// deliverCapabilityReport sends the assembled report with bounded retries.
// The send function is injected so tests can exercise the retry loop
// without standing up a WebSocket; the backoff also yields on b.done so a
// shutting-down bridge abandons the report immediately.
func (b *Bridge) deliverCapabilityReport(report map[string]interface{}, probeResult string, send func(Message) error) {
	for attempt := 1; attempt <= capabilityReportRetries; attempt++ {
		err := send(Message{
			Type:      "bridge:capability_report",
			Payload:   report,
			Timestamp: time.Now().UnixMilli(),
		})
		if err == nil {
			b.logInfo("[%s] Capability report sent (version=%s callbackProbe=%s e2ee=%v)",
				logger.ModBridge, report["version"], probeResult, report["e2ee"])
			return
		}
		b.logWarn("[%s] Capability report send failed (attempt %d/%d): %v",
			logger.ModBridge, attempt, capabilityReportRetries, err)
		select {
		case <-b.done:
			return
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}
	b.logError("[%s] Capability report abandoned after %d attempts", logger.ModBridge, capabilityReportRetries)
}

// handleHandshakeMismatch reacts to the server's pairing verdict: the
// machine is degraded (logged server-side, shown in the web UI) and the
// human at this machine needs to know why their tasks may not run.
func (b *Bridge) handleHandshakeMismatch(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	detail := "unknown"
	if raw, ok := payload["mismatches"]; ok {
		detail = fmt.Sprintf("%v", raw)
	}
	b.logError("[%s] Handshake mismatch from server: %s", logger.ModBridge, detail)
	// Desktop notification so an unattended machine still surfaces the
	// degradation; a missing notify-send is not worth failing over.
	_ = notify.Send(notify.Notification{
		Title:   "Open Agents Bridge: connection degraded",
		Message: "The server rejected this bridge's capability report: " + detail,
		Urgency: "critical",
	})
}
