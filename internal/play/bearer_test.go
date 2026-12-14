package play

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// A handler passes on to katalog-api a bearer of the request's
// Authorization alone: a stream pass in "Authorization: Stream", in any
// case of the scheme, goes nowhere, even where a handler is reached with
// the header still on (the auth middleware takes it off first). (#8)
func TestAStreamPassInTheHeaderIsNotPassedOnToKatalog(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	h := &Handler{Catalog: catalog.New(srv.URL)}
	rt := chi.NewRouter()
	rt.Get("/api/play/subs/{subID}.vtt", h.SidecarSubtitle)
	rt.Get("/api/play/fonts/{fontID}.ttf", h.Font)
	for _, path := range []string{"/api/play/subs/s1.vtt", "/api/play/fonts/f1.ttf"} {
		for header, want := range map[string]string{
			"Stream c2VuZGVy.c2ln": "", "stream c2VuZGVy.c2ln": "", "Bearer eyJhbGci.e30.c2ln": "Bearer eyJhbGci.e30.c2ln",
		} {
			mu.Lock()
			seen = nil
			mu.Unlock()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", header)
			rt.ServeHTTP(httptest.NewRecorder(), req)
			mu.Lock()
			if len(seen) != 1 || seen[0] != want {
				t.Errorf("%s with %q: katalog-api was sent %q, want %q", path, header, seen, want)
			}
			mu.Unlock()
		}
	}
}
