package protocol

import "testing"

// A frame without an id is a notification nobody waits on: never worth a
// warning. A frame with an id is a request that expects a reply.
func TestIsNotification(t *testing.T) {
	cases := []struct {
		name string
		msg  map[string]interface{}
		want bool
	}{
		{"no id", map[string]interface{}{"method": "_cognition.ai/output"}, true},
		{"null id", map[string]interface{}{"id": nil}, true},
		{"plain method without id", map[string]interface{}{"method": "foo/bar"}, true},
		{"numeric id", map[string]interface{}{"id": float64(7)}, false},
		{"string id", map[string]interface{}{"id": "a1"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isNotification(c.msg); got != c.want {
				t.Fatalf("isNotification(%v) = %v, want %v", c.msg, got, c.want)
			}
		})
	}
}

func TestFirstUnknownRequestWarnsOncePerMethod(t *testing.T) {
	a := &ACPAdapter{}
	if !a.firstUnknownRequest("x/y") {
		t.Fatal("first sighting must report true")
	}
	if a.firstUnknownRequest("x/y") {
		t.Fatal("second sighting of the same method must report false")
	}
	if !a.firstUnknownRequest("x/z") {
		t.Fatal("a different method must report true")
	}
}
