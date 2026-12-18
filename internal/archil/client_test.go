package archil

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSettled(t *testing.T) {
	for status, want := range map[string]bool{
		StatusRunning: true, StatusPaused: true, StatusStopped: true,
		"pending": false, "pausing": false, "stopping": false,
	} {
		if got := Settled(status); got != want {
			t.Errorf("Settled(%q) = %v, want %v", status, got, want)
		}
	}
}

// A window that closes while its sandbox is pausing must see "paused", not "pausing", so it
// offers to wake the sandbox instead of treating the session as gone.
func TestWaitSettledWaitsOutPausing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := "pausing"
		if calls.Add(1) >= 3 {
			status = StatusPaused
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"id": "sbx-1", "status": status}})
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, apiKey: "k", HTTP: srv.Client()}
	sb, err := c.WaitSettled(context.Background(), "sbx-1")
	if err != nil {
		t.Fatal(err)
	}
	if sb.Status != StatusPaused || calls.Load() != 3 {
		t.Fatalf("got %q after %d calls, want paused after 3", sb.Status, calls.Load())
	}
}
