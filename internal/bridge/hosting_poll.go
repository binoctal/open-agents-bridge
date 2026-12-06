package bridge

import (
	"slices"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/deploysource"
	"github.com/binoctal/open-agents-bridge/internal/logger"
)

// hostingPollInterval: a deploy or preview click waits on this tick, and each
// tick is one Workers GET per machine (rows only exist after an explicit
// click, so the common response is empty).
const hostingPollInterval = time.Minute

// hostingPollLoop asks the platform for user-requested hosting work: deploy
// source packs and local compose previews (one response), then session
// preview snapshot packs. Everything is session-scoped; the API only offers
// rows whose session lives on this machine.
func (b *Bridge) hostingPollLoop() {
	ticker := time.NewTicker(hostingPollInterval)
	defer ticker.Stop()

	deployPolling := true
	for {
		select {
		case <-b.done:
			return
		case <-ticker.C:
			if b.standby.Load() {
				continue
			}
			if deployPolling {
				// false = the API withheld source_upload from this machine
				// (executor form): stop polling deploys, keep previews.
				deployPolling = b.pollHostedDeploys()
			}
			b.pollSessionPreviews()
		}
	}
}

// claimHosting takes the in-flight slot for key; false means the item is
// already being worked on.
func (b *Bridge) claimHosting(key string) bool {
	b.hostingInFlightMu.Lock()
	defer b.hostingInFlightMu.Unlock()
	if b.hostingInFlight == nil {
		b.hostingInFlight = make(map[string]bool)
	}
	if b.hostingInFlight[key] {
		return false
	}
	b.hostingInFlight[key] = true
	return true
}

func (b *Bridge) hostingDone(key string) {
	b.hostingInFlightMu.Lock()
	defer b.hostingInFlightMu.Unlock()
	delete(b.hostingInFlight, key)
}

// hostingRoot is the directory a pack reads: the session's own checkout when
// the platform sent one, else the project this bridge runs in.
func (b *Bridge) hostingRoot(workDir string) string {
	if workDir != "" {
		return workDir
	}
	return b.worktreeManager.ProjectDir()
}

// pollHostedDeploys fetches and dispatches one batch of pending source packs
// and local-preview work. Every failure is logged and skipped; the row stays
// pending server-side, so the next tick retries it. The return value is false
// only when the API's features array explicitly withholds source_upload from
// this machine.
func (b *Bridge) pollHostedDeploys() bool {
	resp, err := b.apiClient.GetPendingHostedDeploys()
	if err != nil {
		b.logDebug("[%s] deploy: pending poll failed: %v", logger.ModDeploy, err)
		return true
	}
	if resp.Features != nil && !slices.Contains(resp.Features, api.FeatureSourceUpload) {
		b.logInfo("[%s] deploy: source_upload not granted to this machine (executor form); deploy source polling disabled",
			logger.ModDeploy)
		return false
	}

	for _, d := range resp.Deploys {
		key := "deploy:" + d.DeploymentID
		if !b.claimHosting(key) {
			continue
		}
		root := b.hostingRoot(d.WorkDir)
		if d.Tier == "image" {
			// Image tier: build locally, upload tars + rewritten compose; the
			// source tree stays on this machine. Same-machine BYO rows take the
			// declare-only path instead: tars never leave this device.
			if deploysource.SameMachineTier(d.NodeID) {
				b.logInfo("[%s] deploy: image-tier local declare for session %s (deployment %s on node %s)",
					logger.ModDeploy, d.SessionID, d.DeploymentID, d.NodeID)
				go func(work api.HostedDeployWork) {
					defer b.hostingDone(key)
					deploysource.RunLocalTierUpload(b.apiClient, work.SessionID, work.DeploymentID, root, work.NodeArch, b.logInfo)
				}(d)
				continue
			}
			b.logInfo("[%s] deploy: image-tier build requested for session %s (deployment %s)",
				logger.ModDeploy, d.SessionID, d.DeploymentID)
			go func(work api.HostedDeployWork) {
				defer b.hostingDone(key)
				deploysource.RunImageTierUpload(b.apiClient, work.SessionID, work.DeploymentID, root, work.NodeArch, b.logInfo)
			}(d)
			continue
		}
		b.logInfo("[%s] deploy: source pack requested for session %s (deployment %s)",
			logger.ModDeploy, d.SessionID, d.DeploymentID)
		go func(work api.HostedDeployWork) {
			defer b.hostingDone(key)
			deploysource.RunSourceUpload(b.apiClient, work.SessionID, work.DeploymentID, root, b.logInfo, resp.Features)
		}(d)
	}

	// Local compose previews ride the same response: pending starts and stop
	// intents, already filtered to this machine server-side.
	for _, lp := range resp.LocalPreviews {
		key := "local:" + lp.SessionID
		if !b.claimHosting(key) {
			continue
		}
		b.logInfo("[%s] local preview: %s requested for session %s", logger.ModDeploy, lp.Action, lp.SessionID)
		root := b.hostingRoot(lp.WorkDir)
		go func(work api.LocalPreviewWork) {
			defer b.hostingDone(key)
			deploysource.RunLocalPreview(b.apiClient, work, root, b.logInfo)
		}(lp)
	}
	return true
}

// pollSessionPreviews fetches and dispatches one batch of pending session
// work_dir packs. Failures are logged and skipped; the row stays pending
// server-side, so the next tick retries it (declare's skip-list keeps the
// retry cheap).
func (b *Bridge) pollSessionPreviews() {
	previews, err := b.apiClient.GetPendingSessionPreviews()
	if err != nil {
		b.logDebug("[%s] session preview: pending poll failed: %v", logger.ModDeploy, err)
		return
	}

	for _, p := range previews {
		if p.WorkDir == "" {
			// Session row without a stored work_dir; nothing this bridge could
			// pack. The row stays pending and visible server-side.
			b.logInfo("[%s] session preview: no work_dir stored for preview %s (session %s); skipping",
				logger.ModDeploy, p.InstanceID, p.SessionID)
			continue
		}
		key := "preview:" + p.InstanceID
		if !b.claimHosting(key) {
			continue
		}
		b.logInfo("[%s] session preview: work_dir pack requested for session %s (preview %s)",
			logger.ModDeploy, p.SessionID, p.InstanceID)
		go func(work api.SessionPreviewWork) {
			defer b.hostingDone(key)
			deploysource.RunSessionPreviewUpload(b.apiClient, work, b.logInfo)
		}(p)
	}
}
