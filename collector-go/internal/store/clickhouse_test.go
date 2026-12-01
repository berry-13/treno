package store

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// Close must wait for an insert already in flight and then drain the rows
// that queued up behind it (Codex review on #8).
func TestCloseDrainsBehindActiveFlush(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	var mu sync.Mutex
	got := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		started <- struct{}{}
		if strings.Contains(string(b), `"n":1`) {
			<-release // first batch blocks until released
		}
		mu.Lock()
		got += strings.Count(string(b), "\n")
		mu.Unlock()
		if !strings.Contains(r.URL.RawQuery, "date_time_input_format=best_effort") {
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	s := NewCHSink(srv.URL + "/go")
	s.Queue("train_runs", core.Obj{{K: "n", V: 1.0}})
	go s.Flush("")
	<-started // first insert in flight
	s.Queue("train_runs", core.Obj{{K: "n", V: 2.0}})
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	close(release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if got != 2 {
		t.Fatalf("inserted %d rows, want 2 (row behind the active flush was dropped)", got)
	}
	if s.QueuedRows() != 0 {
		t.Fatalf("%d rows still queued", s.QueuedRows())
	}
}
