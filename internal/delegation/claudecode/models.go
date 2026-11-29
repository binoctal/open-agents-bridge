package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

const (
	// defaultBaseURL is the interface address of Anthropic's own platform,
	// used when a profile names none.
	defaultBaseURL = "https://api.anthropic.com"
	// anthropicVersion is the header version every request carries.
	anthropicVersion = "2023-06-01"
	// modelsTimeout bounds the whole request.
	modelsTimeout = 5 * time.Second
	// modelsMaxBytes is the most that is read of a response.
	modelsMaxBytes = 1 << 20
)

// errModelsUnavailable reports that a model list could not be obtained. The
// text names the reason and never a credential: callers turn it into a notice.
var errModelsUnavailable = errors.New("model list unavailable")

// ListModels asks the platform of a profile for its model list: the ids of
// `data[]`. The request goes straight from the device to the platform and
// carries no task content. It follows no redirect, so a credential is never
// taken to another host. Any failure — non-2xx, redirect, timeout, a
// response over the limit, a body that does not parse — is an error, which
// means "no list", never a reason to refuse a round.
func (e *Engine) ListModels(ctx context.Context, p engine.Profile, transport http.RoundTripper) ([]string, error) {
	base := strings.TrimRight(strings.TrimSpace(p.Vars[envBaseURL]), "/")
	if base == "" {
		base = defaultBaseURL
	}
	target := base + "/v1/models"

	client := &http.Client{
		Timeout: modelsTimeout,
		// A 3xx comes back as a response instead of being followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if transport != nil {
		client.Transport = transport
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: bad interface address", errModelsUnavailable)
	}
	// The header follows the kind of credential: an API key, else a token.
	// Without one there is nothing to ask with: no request leaves the device.
	apiKey := p.Vars[envAPIKey]
	token := p.Vars[envAuthToken]
	if token == "" {
		token = p.Vars[envOAuthToken]
	}
	if apiKey == "" && token == "" {
		return nil, fmt.Errorf("%w: the profile carries no credential", errModelsUnavailable)
	}
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("anthropic-version", anthropicVersion)

	resp, err := client.Do(req)
	if err != nil {
		// The error text of a transport can name the URL; keep only the class.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, fmt.Errorf("%w: timed out", errModelsUnavailable)
		}
		return nil, fmt.Errorf("%w: request failed", errModelsUnavailable)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, fmt.Errorf("%w: redirect not followed", errModelsUnavailable)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("%w: status %d", errModelsUnavailable, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, modelsMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: response could not be read", errModelsUnavailable)
	}
	if len(body) > modelsMaxBytes {
		return nil, fmt.Errorf("%w: response over %d bytes", errModelsUnavailable, modelsMaxBytes)
	}

	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Data == nil {
		return nil, fmt.Errorf("%w: response is not a model list", errModelsUnavailable)
	}
	models := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			models = append(models, id)
		}
	}
	return models, nil
}
