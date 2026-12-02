package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
)

type Client struct {
	baseURL      string
	machineToken string
	httpClient   *http.Client
	// slowClient backs the source-upload calls (declare/complete/PUT): their
	// bodies run to megabytes (a full tree manifest) or tens of MB (a single
	// R2 object), and both cross the same lossy links the 30s heartbeat
	// budget was sized for. Every caller is a best-effort background loop,
	// so a long deadline only slows the retry, never the bridge itself.
	slowClient *http.Client
	// blobClient backs single PUTs of image-tier tars: a 4.5GiB tar at a
	// realistic home uplink needs tens of minutes, past slowClient's 5min
	// by an order of magnitude. Only the oversized bodies ride it.
	blobClient *http.Client
}

func NewClient(cfg *config.Config) *Client {
	// Derive API URL from WebSocket URL
	baseURL := cfg.ServerURL
	if len(baseURL) > 3 && baseURL[:3] == "wss" {
		baseURL = "https" + baseURL[3:]
	} else if len(baseURL) > 2 && baseURL[:2] == "ws" {
		baseURL = "http" + baseURL[2:]
	}
	// Remove /ws suffix if present
	if len(baseURL) > 3 && baseURL[len(baseURL)-3:] == "/ws" {
		baseURL = baseURL[:len(baseURL)-3]
	}

	return &Client{
		baseURL:      baseURL,
		machineToken: cfg.MachineToken,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		slowClient:   &http.Client{Timeout: 5 * time.Minute},
		blobClient:   &http.Client{Timeout: 60 * time.Minute},
	}
}

func (c *Client) request(method, path string, body interface{}) ([]byte, error) {
	data, _, err := c.requestClient(c.httpClient, method, path, body)
	return data, err
}

// requestWithStatus is like request but also returns the HTTP status code,
// which preview-hosting error handling needs to distinguish error codes
// (e.g. PREVIEW_QUOTA_EXCEEDED) without re-parsing the wrapped error string.
func (c *Client) requestWithStatus(method, path string, body interface{}) ([]byte, int, error) {
	return c.requestClient(c.httpClient, method, path, body)
}

// maxStatusBody bounds what is read of an answer that is handed back with
// its status: the body is parsed by the caller, so it must not be trusted to
// be small.
const maxStatusBody = 4 << 20

// GetWithStatusTimeout performs one GET with the machine token and hands back
// the status together with the raw body — for an error status too. A caller
// that must tell error codes apart (the delegation config) reads the body
// itself instead of a wrapped error text. The deadline is the caller's, so an
// interactive command never waits out the 30s heartbeat budget. The body is
// read up to a fixed limit; past it the status comes back with an error and
// no body.
func (c *Client) GetWithStatusTimeout(path string, timeout time.Duration) ([]byte, int, error) {
	req, err := http.NewRequest(http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.machineToken)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBody+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if len(body) > maxStatusBody {
		return nil, resp.StatusCode, fmt.Errorf("response over %d bytes", maxStatusBody)
	}
	return body, resp.StatusCode, nil
}

// PostWithStatusTimeout performs one JSON POST with the machine token and
// hands back the status with the body (bounded like GetWithStatusTimeout).
// status is 0 when no answer came at all.
func (c *Client) PostWithStatusTimeout(path string, body any, timeout time.Duration) ([]byte, int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.machineToken)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBody+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if len(out) > maxStatusBody {
		return nil, resp.StatusCode, fmt.Errorf("response over %d bytes", maxStatusBody)
	}
	return out, resp.StatusCode, nil
}

// requestClient is requestWithStatus against an explicit client, so the fat
// source-upload calls (declare/complete) can take the slowClient deadline.
func (c *Client) requestClient(client *http.Client, method, path string, body interface{}) ([]byte, int, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, 0, err
	}

	req.Header.Set("Authorization", "Bearer "+c.machineToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}

	if resp.StatusCode >= 400 {
		return respBody, resp.StatusCode, fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	return respBody, resp.StatusCode, nil
}

// Permission Rules

type PermissionRule struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern"`
	Tool    string `json:"tool"`
	Action  string `json:"action"`
}

func (c *Client) GetPermissionRules(project string) ([]PermissionRule, error) {
	path := "/api/bridge/permission-rules"
	if project != "" {
		path += "?project=" + project
	}

	data, err := c.request("GET", path, nil)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Rules []PermissionRule `json:"rules"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	return resp.Rules, nil
}

// Scanner Rules

// ScannerRule is an organization-wide scanner rule managed in the admin panel.
// The field names match scanner.CustomRuleDef so the two sets can be merged
// without a translation step; the conversion still happens in the bridge, to
// keep this transport package free of a dependency on the scanner.
type ScannerRule struct {
	ID       string `json:"id"`
	Pattern  string `json:"pattern"`
	Category string `json:"category"`
	Level    string `json:"level"`
	Title    string `json:"title"`
	Desc     string `json:"desc"`
}

func (c *Client) GetScannerRules() ([]ScannerRule, error) {
	data, err := c.request("GET", "/api/bridge/scanner-rules", nil)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Rules []ScannerRule `json:"rules"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	return resp.Rules, nil
}

// Command Alert Rules

// CommandAlertRule is an organization-wide rule matched against the command a
// permission request is asking to run.
type CommandAlertRule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Pattern     string `json:"pattern"`
	Severity    string `json:"severity"`
	Action      string `json:"action"`
	Description string `json:"description"`
}

func (c *Client) GetCommandAlertRules() ([]CommandAlertRule, error) {
	data, err := c.request("GET", "/api/bridge/command-alert-rules", nil)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Rules []CommandAlertRule `json:"rules"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	return resp.Rules, nil
}

// SecurityAlert is an alert this machine raised. The server takes the machine and
// the user from the token, so neither is sent here.
type SecurityAlert struct {
	RuleID      string `json:"ruleId"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Command     string `json:"command,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
}

func (c *Client) ReportSecurityAlert(alert SecurityAlert) error {
	_, err := c.request("POST", "/api/bridge/security-alert", alert)
	return err
}

// PermissionDecision is a permission request this machine's own rules engine
// resolved without ever asking the server. Those requests never reach the
// WebSocket path that records every other approval, so without this report the
// audit table would show a machine's human approvals and silently omit
// everything its rules decided.
//
// As with SecurityAlert, the machine and the user come from the token — this is
// the table whose entire purpose is saying who let something through, so the
// sender does not get to name itself.
type PermissionDecision struct {
	ID             string         `json:"id"`
	Approved       bool           `json:"approved"`
	RuleID         string         `json:"ruleId,omitempty"`
	SessionID      string         `json:"sessionId,omitempty"`
	PermissionType string         `json:"permissionType,omitempty"`
	ToolName       string         `json:"toolName,omitempty"`
	Description    string         `json:"description,omitempty"`
	Detail         map[string]any `json:"detail,omitempty"`
	Risk           string         `json:"risk,omitempty"`
	// DecidedAt is when the bridge decided, not when the server heard about it:
	// network latency is not part of how long an approval took.
	DecidedAt string `json:"decidedAt,omitempty"`
}

func (c *Client) ReportPermissionDecision(d PermissionDecision) error {
	_, err := c.request("POST", "/api/bridge/permission-decision", d)
	return err
}

// Agent Config

type AgentConfig struct {
	SystemPrompt string     `json:"systemPrompt"`
	Steering     []Steering `json:"steering"`
	AllowedTools []string   `json:"allowedTools"`
	DeniedTools  []string   `json:"deniedTools"`
}

type Steering struct {
	Type string `json:"type"`
	Rule string `json:"rule"`
}

func (c *Client) GetAgentConfig(agentID string) (*AgentConfig, error) {
	data, err := c.request("GET", "/api/bridge/agents/"+agentID, nil)
	if err != nil {
		return nil, err
	}

	var cfg AgentConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// Session List (for restore on startup)

type SessionInfo struct {
	ID              string `json:"id"`
	CLIType         string `json:"cliType"`
	WorkDir         string `json:"workDir"`
	Status          string `json:"status"`
	EffectiveStatus string `json:"effectiveStatus"`
	StartedAt       int64  `json:"startedAt"`
	EndedAt         int64  `json:"endedAt,omitempty"`
}

// ListSessions fetches the machine's recent sessions for restore-on-reconnect.
// It uses the machine-token-scoped /api/bridge/sessions endpoint: the old
// /api/sessions path is user-JWT authenticated and answered 401 "Invalid
// token" for every restore after a reconnect (2026-09-21 e2e). The machine
// identity comes from the token itself, not from a query parameter.
func (c *Client) ListSessions(limit int) ([]SessionInfo, error) {
	path := fmt.Sprintf("/api/bridge/sessions?limit=%d", limit)

	data, err := c.request("GET", path, nil)
	if err != nil {
		return nil, err
	}

	var sessions []SessionInfo
	if err := json.Unmarshal(data, &sessions); err != nil {
		// API may wrap in { sessions: [...] }
		var resp struct {
			Sessions []SessionInfo `json:"sessions"`
		}
		if err2 := json.Unmarshal(data, &resp); err2 != nil {
			return nil, err
		}
		sessions = resp.Sessions
	}

	return sessions, nil
}

// Session Messages (for resume context)

type MessageInfo struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	Timestamp int64  `json:"timestamp"`
}

func (c *Client) GetSessionMessages(sessionID string, limit int) ([]MessageInfo, error) {
	path := fmt.Sprintf("/api/sessions/%s/messages?limit=%d", sessionID, limit)

	data, err := c.request("GET", path, nil)
	if err != nil {
		return nil, err
	}

	var messages []MessageInfo
	if err := json.Unmarshal(data, &messages); err != nil {
		var resp struct {
			Messages []MessageInfo `json:"messages"`
		}
		if err2 := json.Unmarshal(data, &resp); err2 != nil {
			return nil, err
		}
		messages = resp.Messages
	}

	return messages, nil
}

// Session Reporting

type SessionReport struct {
	SessionID string `json:"sessionId"`
	CLIType   string `json:"cliType"`
	WorkDir   string `json:"workDir"`
	Status    string `json:"status"`
	Protocol  string `json:"protocol,omitempty"`
}

func (c *Client) ReportSession(report SessionReport) error {
	_, err := c.request("POST", "/api/bridge/sessions", report)
	return err
}

// Device-key challenge (bridge-abuse-hardening 4b.2): the nonce to sign for
// the next WS upgrade. A null nonce means the server has no public key bound
// for this machine (gray-allow posture) and the upgrade needs no signature.
func (c *Client) GetWSChallenge() (string, error) {
	data, err := c.request("POST", "/api/bridge/ws-challenge", nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.Nonce, nil
}

// Message Storage

type MessageReport struct {
	SessionID string                 `json:"sessionId"`
	Role      string                 `json:"role"`
	Content   string                 `json:"content"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

func (c *Client) StoreMessage(msg MessageReport) (string, error) {
	data, err := c.request("POST", "/api/bridge/messages", msg)
	if err != nil {
		return "", err
	}

	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}

	return resp.ID, nil
}

// Preview hosting (add-preview-hosting, task 4.3)
//
// The bridge is the only party that ever touches source: it builds the
// merged worktree locally, hashes the static output, and uploads just the
// bytes over these three calls. Every method here is best-effort by design
// from the caller's point of view — see preview.RunAndUpload, which is the
// only place that calls them and never lets a failure reach the mission.

// PreviewFile is one entry in an upload manifest: a relative, forward-slash
// path plus its content hash and byte size. Mirrors the platform's
// ManifestFile (apps/api/src/services/preview-deployments.ts).
type PreviewFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Compression labels the payload codec (image-tier-gzip-and-default D2);
	// omitted = plain bytes. The agent ignores it (docker load sniffs
	// content); the API validates the enum and passes it through.
	Compression string `json:"compression,omitempty"`
	// LocalPath is the same-machine declare-only mode (byo-hosting-node D3):
	// non-empty means the blob NEVER uploads to R2 — the hosting node on
	// this same host imports it from that absolute path (under the node's
	// scratch root, sha-verified there). Only BYO-placed rows may carry it;
	// the API rejects the mode anywhere else.
	LocalPath string `json:"localPath,omitempty"`
}

// PreviewUpload is one presigned PUT target the platform wants filled in.
// Files already present in the bucket (a revive hitting the skip-list) are
// simply absent from this list — nothing to compare against, just upload
// exactly what comes back.
type PreviewUpload struct {
	Path string `json:"path"`
	URL  string `json:"url"`
}

// DeclarePreviewResponse is the 201 body from POST .../previews.
type DeclarePreviewResponse struct {
	PreviewID string          `json:"previewId"`
	Subdomain string          `json:"subdomain"`
	URL       string          `json:"url"`
	Revived   bool            `json:"revived"`
	Uploads   []PreviewUpload `json:"uploads"`
}

// PreviewAPIError is the {"error":{"code","message"}} shape every
// preview-hosting failure response carries. Codes include
// PREVIEW_QUOTA_EXCEEDED, PREVIEW_DAILY_LIMIT_EXCEEDED, PREVIEW_TAKEN_DOWN,
// PREVIEW_UPLOAD_UNAVAILABLE, PREVIEW_PLATFORM_BUSY, PREVIEW_INVALID_MANIFEST.
// The bridge never branches on the code — every one of them means "log and
// stop" — but callers may want it for the log line.
type PreviewAPIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *PreviewAPIError) Error() string {
	return fmt.Sprintf("preview API error %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// parsePreviewError turns a non-2xx preview response body into a
// PreviewAPIError when it parses as the documented error shape, otherwise
// returns the original error unchanged.
func parsePreviewError(status int, body []byte, orig error) error {
	if len(body) == 0 {
		return orig
	}
	var wrapped struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil || wrapped.Error.Code == "" {
		return orig
	}
	return &PreviewAPIError{StatusCode: status, Code: wrapped.Error.Code, Message: wrapped.Error.Message}
}

// DeclarePreviewMeta rides the declare body as observability metadata
// (add-deployment-previews D4: rewrite-rate telemetry — how many HTML
// attribute rewrites over how many files). The platform ignores unknown
// body fields, so an older API is unaffected.
type DeclarePreviewMeta struct {
	HTMLRewrites int `json:"htmlRewrites"`
	FileCount    int `json:"fileCount"`
}

// CreatePreview declares (or revives) a preview deployment for a mission
// from a file manifest. jobId here is the bridge-side name for what the
// platform calls missionId. meta may be nil.
func (c *Client) CreatePreview(jobID string, files []PreviewFile, meta *DeclarePreviewMeta) (*DeclarePreviewResponse, error) {
	body := struct {
		Files []PreviewFile       `json:"files"`
		Meta  *DeclarePreviewMeta `json:"meta,omitempty"`
	}{Files: files, Meta: meta}

	data, status, err := c.requestWithStatus("POST", "/api/missions/internal/"+jobID+"/previews", body)
	if err != nil {
		return nil, parsePreviewError(status, data, err)
	}

	var resp DeclarePreviewResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CompletePreviewBody is the complete call's JSON body. Both fields are
// optional (G19 soft-compat on the platform side): a bridge predating
// add-deployment-previews omits them, and the API skips those side effects
// silently. TaskID is the snapshot key ("merge" for the merge-final build);
// Kind is the detection result, honored only absent a user override.
type CompletePreviewBody struct {
	TaskID string `json:"taskId,omitempty"`
	Kind   string `json:"kind,omitempty"`
}

// empty reports whether the body would serialize to nothing — used to keep
// the wire shape of a no-field complete identical to the old bridge's.
func (b CompletePreviewBody) empty() bool {
	return b.TaskID == "" && b.Kind == ""
}

// CompletePreview tells the platform every presigned upload for previewID
// landed, flipping the preview to ready.
func (c *Client) CompletePreview(jobID, previewID string, body CompletePreviewBody) error {
	var payload interface{}
	if !body.empty() {
		payload = body
	}
	data, status, err := c.requestWithStatus("POST", "/api/missions/internal/"+jobID+"/previews/"+previewID+"/complete", payload)
	if err != nil {
		return parsePreviewError(status, data, err)
	}
	return nil
}

// ReportArtifactKind upserts the mission-level artifact kind
// (POST /internal/:missionId/artifact-kind). Called after every build
// detection, preview or not — a Next non-export build never produces a
// preview row, and the runtime classification is the one thing PreviewCard
// can still render a teaser from.
func (c *Client) ReportArtifactKind(jobID, kind string) error {
	data, status, err := c.requestWithStatus("POST", "/api/missions/internal/"+jobID+"/artifact-kind", map[string]string{"kind": kind})
	if err != nil {
		return parsePreviewError(status, data, err)
	}
	return nil
}

// PendingRevive is one mission whose preview the user asked to regenerate
// while this machine was offline or busy.
type PendingRevive struct {
	MissionID string `json:"missionId"`
	PreviewID string `json:"previewId"`
}

// GetPendingRevives polls for user-requested preview rebuilds. Piggybacked
// on whatever periodic poll loop the bridge already runs (task 4.4).
func (c *Client) GetPendingRevives() ([]PendingRevive, error) {
	data, err := c.request("GET", "/api/missions/internal/previews/pending-revives", nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Revives []PendingRevive `json:"revives"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return resp.Revives, nil
}

// UploadPreviewFile PUTs raw file bytes to a presigned R2 upload URL. The
// signature covers UNSIGNED-PAYLOAD with SignedHeaders=host only, so this
// deliberately sends no headers beyond what net/http sets automatically
// (Content-Length) — an extra header (e.g. Content-Type) can invalidate the
// signature.
func (c *Client) UploadPreviewFile(url string, data []byte) error {
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	// slowClient: a single object rides the same lossy links at up to 25MB,
	// well past the 30s heartbeat budget. Image-tier tars run to GiBs and
	// need blobClient's hour instead. Both carry no default headers of their
	// own (only a timeout), so they are safe for presigned URLs.
	client := c.slowClient
	if len(data) > 256<<20 {
		client = c.blobClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("preview upload PUT failed %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// Hosted deployment source upload (add-coolify-hosting, tasks 4.1-4.3).
//
// The deploy tier's artifact bridge: the working source tree (not a build
// output) rides the same two-phase protocol as previews — declare the
// manifest, PUT each presigned object, complete. The only trigger is a
// `pending` hosted_deployments row the user created with an explicit deploy
// click; nothing here ever runs on the task-completed or merge paths, so
// zero source leaves the machine unless the user asked for it.

// HostedDeployWork is one pending source pack the platform asked this
// machine to produce (GET /internal/hosted-deployments/pending). Tier is
// "image" for image-tier rows (docker-image-deploy-tier) and "" or "source"
// otherwise; an old API omitting the field keeps today's source-tier path.
// NodeArch (fix-image-tier-arch-mismatch) is the target node's arch fact
// from the registry ("amd64"|"arm64"), present only when the platform knows
// it: an old API, or one omitting the field for a missing/abnormal registry
// row, leaves it empty and the image tier pins --platform to the amd64
// default. NodeID (byo-hosting-node D3) is the row's target hosting node —
// when it matches THIS machine's registered node id, the image tier takes
// the local declare-only path (tars never leave the device); absent on old
// APIs and NULL legacy rows, which both keep the R2 path unchanged. Old
// bridges ignore the extra JSON members entirely.
type HostedDeployWork struct {
	MissionID    string `json:"missionId"`
	DeploymentID string `json:"deploymentId"`
	Tier         string `json:"tier"`
	NodeArch     string `json:"nodeArch,omitempty"`
	NodeID       string `json:"nodeId,omitempty"`
}

// PendingHostedDeploys wraps the pending poll response: the work items plus
// the API's advertised protocol features. Features are the version-skew
// guard -- a new bridge against an old API sees none and must fall back to
// the single-shot declare instead of half-declaring a chunked tree (which
// the old API would silently treat as the whole manifest).
// LocalPreviews (local-compose-preview) rides the same poll: stacks the
// user asked this machine to compose up/stop LOCALLY. An old API omitting
// the member reads as none.
type PendingHostedDeploys struct {
	Deploys       []HostedDeployWork `json:"deploys"`
	Features      []string           `json:"features"`
	LocalPreviews []LocalPreviewWork `json:"localPreviews"`
}

// LocalPreviewWork is one local-preview item: compose the mission's stack up
// ("start") or down-to-stopped ("stop") on THIS machine and report the
// outcome. IngressService/IngressPort ride a start item when the mission has
// a hosted-deployment declaration (design D3: the declared ingress beats
// compose ps port guessing); they are empty for never-hosted missions.
type LocalPreviewWork struct {
	MissionID      string `json:"missionId"`
	Action         string `json:"action"` // "start" | "stop"
	IngressService string `json:"ingressService,omitempty"`
	IngressPort    int    `json:"ingressPort,omitempty"`
}

// LocalPreviewReport settles one work item. Status is exactly the API's
// settle vocabulary: "running" (with URLs), "stopped" or "failed". The API
// rejects anything that is not a legal transition off the row's current
// state (e.g. running without a preceding user request), which is how a
// stale bridge is kept from resurrecting state.
type LocalPreviewReport struct {
	Status      string   `json:"status"`
	URLs        []string `json:"urls,omitempty"`
	ComposePath string   `json:"composePath,omitempty"`
	FailReason  string   `json:"failReason,omitempty"`
	FailLogTail string   `json:"failLogTail,omitempty"`
}

// FeatureSourceUpload (fix-deploy-source-dual-claim): the API grants it only
// to non-executor machines. A poll response whose features array is present
// without it means this registration is an executor form (hosting-node
// runner) and must not pack source trees — the deploy source poll loop stops.
const FeatureSourceUpload = "source_upload"

// GetPendingHostedDeploys polls for user-requested source packs. Rows only
// exist after an explicit deploy click by the mission owner, so the common
// response is an empty list.
func (c *Client) GetPendingHostedDeploys() (*PendingHostedDeploys, error) {
	data, err := c.request("GET", "/api/missions/internal/hosted-deployments/pending", nil)
	if err != nil {
		return nil, err
	}
	var resp PendingHostedDeploys
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReportLocalPreview settles one local-preview work item claimed off the
// pending poll. Lives under /internal/ with the machine token, same auth and
// trust as declare-source. A failed send is NOT retried here: the row stays
// in its pre-report state server-side, the next poll re-offers the item, and
// re-execution is idempotent (compose up -d / stop on an already-settled
// stack are no-ops) -- recovery by re-run, not by retry bookkeeping.
func (c *Client) ReportLocalPreview(missionID string, report LocalPreviewReport) error {
	_, err := c.request("POST", "/api/missions/internal/"+missionID+"/local-previews/report", report)
	return err
}

// DeclareSourceResponse mirrors the platform's declareSource result: presigned
// PUTs only for objects not already in the bucket (skip-list economics — a
// re-pack after a crash uploads only what is missing).
type DeclareSourceResponse struct {
	DeploymentID string          `json:"deploymentId"`
	Uploads      []PreviewUpload `json:"uploads"`
}

// DeclareChunk switches a declare to the chunked protocol for large trees
// (a 7.5k-file manifest blows the API worker's CPU budget in one request).
// TotalBytes is the WHOLE pack, not the slice — the platform's quota gate and
// source_bytes stamp both key off it, on every part.
type DeclareChunk struct {
	Part       int   `json:"part"`
	TotalParts int   `json:"total_parts"`
	TotalBytes int64 `json:"total_bytes"`
}

// DeclareHostedSource declares a deployment's source manifest and returns the
// presigned PUT targets. composePath is the packer's convention detection
// result (hosted-compose-stacks 3.1): empty on single-container trees — the
// platform then treats the declare exactly as before this field existed.
// chunk non-nil declares one slice of a chunked upload (nil = single-shot,
// the pre-chunking wire shape). The platform rejects sensitive paths loudly
// (SOURCE_SENSITIVE_FILE) — the bridge strips them at pack time, so a
// rejection here means the local packer and the platform disagree and is
// worth surfacing verbatim.
func (c *Client) DeclareHostedSource(missionID, deploymentID string, files []PreviewFile, composePath string, chunk *DeclareChunk) (*DeclareSourceResponse, error) {
	// The chunk fields are POINTERS: nil (single-shot) must omit all three --
	// the legacy wire shape old platforms parse -- while a non-nil chunk must
	// serialize every field even at its zero value, because the platform
	// switches to chunked mode on all three being present. Plain int fields
	// with omitempty dropped "part" from the first slice's body once: the API
	// silently declared that slice as the whole tree and assembly 404'd on
	// part-0 forever (observed on vnivni 2026-10-30: parts 1-9 in R2,
	// part-0 never landed).
	body := struct {
		Files       []PreviewFile `json:"files"`
		ComposePath string        `json:"compose_path,omitempty"`
		Part        *int          `json:"part,omitempty"`
		TotalParts  *int          `json:"total_parts,omitempty"`
		TotalBytes  *int64        `json:"total_bytes,omitempty"`
	}{Files: files, ComposePath: composePath}
	if chunk != nil {
		body.Part, body.TotalParts, body.TotalBytes = &chunk.Part, &chunk.TotalParts, &chunk.TotalBytes
	}

	// slowClient: a full-tree manifest runs to megabytes of JSON across the
	// same lossy links the 30s heartbeat budget was sized for.
	data, status, err := c.requestClient(c.slowClient, "POST",
		"/api/missions/internal/"+missionID+"/hosted-deployments/"+deploymentID+"/declare-source", body)
	if err != nil {
		return nil, parsePreviewError(status, data, err)
	}

	var resp DeclareSourceResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VerifyFile is one {path, sha256} pair of the complete-time verify list --
// the manifest projection the platform would otherwise have to fetch and
// parse back from storage (its own CPU-budget dodge for large trees).
type VerifyFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// CompleteSourceVerify is the chunked complete body: the bridge replays its
// local pack so the platform verifies every object landed without reading
// the assembled manifest.
type CompleteSourceVerify struct {
	Files []VerifyFile `json:"files"`
}

// CompleteHostedSource tells the platform every declared object landed. The
// row stays `pending` on the platform until the hosting-agent seam picks it
// up, and the poll keeps offering it — completing twice is safe (the LIST
// verification is idempotent). verify non-nil (chunked uploads) carries the
// bridge's manifest projection; nil keeps the legacy empty body.
func (c *Client) CompleteHostedSource(missionID, deploymentID string, verify *CompleteSourceVerify) error {
	var payload interface{}
	if verify != nil {
		payload = verify
	}
	data, status, err := c.requestClient(c.slowClient, "POST",
		"/api/missions/internal/"+missionID+"/hosted-deployments/"+deploymentID+"/complete-source", payload)
	if err != nil {
		return parsePreviewError(status, data, err)
	}
	return nil
}

// Session output online preview (session-output-online-preview task 3.1).
//
// The session tier's artifact bridge: the session's work_dir snapshot rides
// the same two-phase protocol (declare -> presigned PUTs -> complete) into
// the session-previews/ R2 namespace. The only trigger is a `pending`
// session_preview_instances row the user created with an explicit preview
// click; discovered through the machine-token-authenticated internal poll.

// SessionPreviewWork is one pending work_dir pack the platform asked this
// machine to produce (GET /api/sessions/internal/session-previews/pending).
type SessionPreviewWork struct {
	InstanceID string `json:"instanceId"`
	SessionID  string `json:"sessionId"`
	SnapshotID string `json:"snapshotId"`
	WorkDir    string `json:"workDir"`
}

// GetPendingSessionPreviews polls for user-requested session preview packs.
// Rows only exist after an explicit preview click by the session owner, so
// the common response is an empty list.
func (c *Client) GetPendingSessionPreviews() ([]SessionPreviewWork, error) {
	data, err := c.request("GET", "/api/sessions/internal/session-previews/pending", nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Previews []SessionPreviewWork `json:"previews"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return resp.Previews, nil
}

// SessionPreviewDeclareResponse mirrors declareSessionPreviewSource: presigned
// PUTs only for objects not already in the bucket (skip-list economics).
type SessionPreviewDeclareResponse struct {
	InstanceID string          `json:"instanceId"`
	Uploads    []PreviewUpload `json:"uploads"`
}

// DeclareSessionPreviewSource declares a snapshot's manifest. The snapshot id
// must match the row's CURRENT request -- a stale bridge retrying a pack the
// user superseded gets SNAPSHOT_STALE (409) and must re-poll pending instead
// of merging old bytes into the new snapshot.
func (c *Client) DeclareSessionPreviewSource(instanceID, snapshotID string, files []PreviewFile) (*SessionPreviewDeclareResponse, error) {
	body := struct {
		InstanceID string        `json:"instanceId"`
		SnapshotID string        `json:"snapshotId"`
		Manifest   []PreviewFile `json:"manifest"`
	}{InstanceID: instanceID, SnapshotID: snapshotID, Manifest: files}

	data, status, err := c.requestWithStatus("POST",
		"/api/sessions/internal/session-previews/declare", body)
	if err != nil {
		return nil, parsePreviewError(status, data, err)
	}

	var resp SessionPreviewDeclareResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CompleteSessionPreviewSource tells the platform every declared object
// landed. The LIST verification is idempotent; completing twice is safe.
func (c *Client) CompleteSessionPreviewSource(instanceID, snapshotID string) error {
	body := struct {
		InstanceID string `json:"instanceId"`
		SnapshotID string `json:"snapshotId"`
	}{InstanceID: instanceID, SnapshotID: snapshotID}

	data, status, err := c.requestWithStatus("POST",
		"/api/sessions/internal/session-previews/complete", body)
	if err != nil {
		return parsePreviewError(status, data, err)
	}
	return nil
}

// FailSessionPreviewSource reports a deterministic pack failure (size caps,
// unreadable files) so the platform fails the row instead of re-offering it
// every poll tick (session-preview-polish 2.3). A SNAPSHOT_STALE 409 means
// the user swapped: the report is dropped, not an error.
func (c *Client) FailSessionPreviewSource(instanceID, snapshotID, detail string) error {
	body := struct {
		InstanceID string `json:"instanceId"`
		SnapshotID string `json:"snapshotId"`
		Detail     string `json:"detail"`
	}{InstanceID: instanceID, SnapshotID: snapshotID, Detail: detail}

	data, status, err := c.requestWithStatus("POST",
		"/api/sessions/internal/session-previews/source-failed", body)
	if err != nil {
		return parsePreviewError(status, data, err)
	}
	return nil
}
