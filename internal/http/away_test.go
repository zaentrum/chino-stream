package http

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// The health checks ask no storage: a media root that hangs never fails them.
func TestTheHealthChecksAskNoStorage(t *testing.T) {
	root := t.TempDir()
	h, err := NewRouter(Deps{FFmpegBin: "ffmpeg", FFprobeBin: "ffprobe", MediaRoot: root, HLSCacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.SetRoots(nil) })
	var asked atomic.Int32
	t.Cleanup(storage.SetBefore(func(string) { asked.Add(1) }))
	for _, path := range []string{"/healthz", "/readyz"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("%d calls on storage", n)
	}
}
