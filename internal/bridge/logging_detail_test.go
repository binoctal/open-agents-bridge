package bridge

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type recordingResponseBody struct {
	io.Reader
	closed bool
}

func (b *recordingResponseBody) Close() error {
	b.closed = true
	return nil
}

func TestDialFailureDetail(t *testing.T) {
	tests := []struct {
		name           string
		nilResponse    bool
		status         int
		body           string
		errText        string
		wantExact      string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:        "resp为空",
			nilResponse: true,
			errText:     "dial boom",
			wantExact:   "dial boom",
		},
		{
			name:    "状态403带体",
			status:  http.StatusForbidden,
			body:    `{"error":"forbidden"}`,
			errText: "websocket: bad handshake",
			wantContains: []string{
				"websocket: bad handshake",
				"status=403",
				`body="{\"error\":\"forbidden\"}"`,
			},
		},
		{
			name:    "体超200字节被截断",
			status:  http.StatusBadGateway,
			body:    strings.Repeat("x", 250),
			errText: "websocket: bad handshake",
			wantContains: []string{
				"status=502",
				`body="` + strings.Repeat("x", 200) + `..."`,
			},
			wantNotContain: []string{strings.Repeat("x", 201)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp *http.Response
			var body *recordingResponseBody
			if !tt.nilResponse {
				body = &recordingResponseBody{Reader: strings.NewReader(tt.body)}
				resp = &http.Response{StatusCode: tt.status, Body: body}
			}

			got := dialFailureDetail(resp, errors.New(tt.errText))

			if tt.wantExact != "" && got != tt.wantExact {
				t.Fatalf("dialFailureDetail() = %q, want %q", got, tt.wantExact)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("dialFailureDetail() = %q, missing %q", got, want)
				}
			}
			for _, unwanted := range tt.wantNotContain {
				if strings.Contains(got, unwanted) {
					t.Errorf("dialFailureDetail() = %q, must not contain %q", got, unwanted)
				}
			}
			if body != nil && !body.closed {
				t.Error("response body was not closed")
			}
		})
	}
}

func TestTruncateResponseBody(t *testing.T) {
	t.Run("超200字节截断", func(t *testing.T) {
		got := truncateResponseBody([]byte(strings.Repeat("x", 250)))
		want := strings.Repeat("x", 200) + "..."
		if got != want {
			t.Fatalf("truncateResponseBody() length = %d, want truncated prefix plus ellipsis", len(got))
		}
	})

	t.Run("空体", func(t *testing.T) {
		if got := truncateResponseBody(nil); got != "" {
			t.Fatalf("truncateResponseBody(nil) = %q, want empty", got)
		}
	})
}
