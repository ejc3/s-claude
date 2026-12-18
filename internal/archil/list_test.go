package archil

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A list whose cursors come round again is an error, never a short list: rm acts on a sandbox
// being absent.
func TestListRefusesACursorSeenBefore(t *testing.T) {
	for _, cycle := range [][]string{{"a", "a"}, {"a", "b", "a"}} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			env := map[string]any{"success": true, "data": map[string]any{"sandboxes": []any{map[string]any{"sandbox_id": "sbx", "name": "x"}}}}
			if n < len(cycle) {
				env["nextCursor"] = cycle[n]
			}
			n++
			_ = json.NewEncoder(w).Encode(env)
		}))
		_, err := New(srv.URL, "k").ListSandboxes(context.Background())
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "twice") {
			t.Errorf("cursors %v: err = %v, want an error", cycle, err)
		}
	}
}
