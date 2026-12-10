package protocol

import "testing"

// Vendor extension notifications (e.g. Devin's _cognition.ai/output) must be
// ignored quietly; an unknown request that wants a reply must still be noticed.
func TestIsExtensionNotification(t *testing.T) {
	cases := []struct {
		name   string
		msg    map[string]interface{}
		method string
		want   bool
	}{
		{"underscore notification", map[string]interface{}{"method": "_cognition.ai/output"}, "_cognition.ai/output", true},
		{"underscore notification with null id", map[string]interface{}{"id": nil}, "_cognition.ai/mcp/serversChanged", true},
		{"underscore request with id", map[string]interface{}{"id": float64(7)}, "_cognition.ai/ask", false},
		{"plain unknown notification", map[string]interface{}{}, "foo/bar", false},
		{"empty method", map[string]interface{}{}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isExtensionNotification(c.msg, c.method); got != c.want {
				t.Fatalf("isExtensionNotification(%v, %q) = %v, want %v", c.msg, c.method, got, c.want)
			}
		})
	}
}
