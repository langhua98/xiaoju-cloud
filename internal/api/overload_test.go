package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLongRequest(t *testing.T) {
	for _, c := range []struct {
		method, path string
		long         bool
	}{
		{"GET", "/thumb/0b5f2c1e-1111-2222-3333-444455556666", false},
		{"POST", "/api/files/x/link", false},
		{"GET", "/relay/files/x", false},
		{"GET", "/dl/x", true},
		{"GET", "/api/files/x/content", true},
		{"PUT", "/api/uploads/x", true},
		{"POST", "/api/ingest", true},
		{"GET", "/api/agent/v1/relay", true},
		{"GET", "/api/agent/v1/stream", true},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if got := longRequest(r); got != c.long {
			t.Errorf("%s %s: long=%v, want %v", c.method, c.path, got, c.long)
		}
	}
}

func TestRouteKeyHidesSecrets(t *testing.T) {
	for in, want := range map[string]string{
		"/thumb/0b5f2c1e-1111-2222-3333-444455556666": "GET /thumb/{id}",
		"/u/secret-token/name.jpg":                    "GET /u/…",
		"/d/secret-token/name.jpg":                    "GET /d/…",
		"/api/s/secret-token":                         "GET /api/s/…",
	} {
		if got := routeKey(httptest.NewRequest("GET", in, nil)); got != want {
			t.Errorf("routeKey(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestGuardBusyAndCounts(t *testing.T) {
	s := &Server{load: newLoadGuard()}
	for range shortSlots { // 名额占满
		s.load.slots <- struct{}{}
	}
	h := s.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))

	// 长请求不排队
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/dl/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("long request: %d", rec.Code)
	}

	// 短请求：客户端放弃了，记一次 canceled
	req := httptest.NewRequest("GET", "/thumb/x", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(ctx))
	s.load.mu.Lock()
	c := s.load.counts["GET /thumb/x"]
	s.load.mu.Unlock()
	if c == nil || c.canceled != 1 {
		t.Fatalf("canceled not counted: %+v", c)
	}
	s.load.timer.Stop()

	// 出错的请求按接口记下
	for range shortSlots {
		<-s.load.slots
	}
	fail := s.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	fail.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/files", nil))
	s.load.mu.Lock()
	c = s.load.counts["GET /api/files"]
	s.load.mu.Unlock()
	if c == nil || c.failed != 1 {
		t.Fatalf("failure not counted: %+v", c)
	}
	if len(s.load.slots) != 0 {
		t.Fatalf("slot not released")
	}
}
