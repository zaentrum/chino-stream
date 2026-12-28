package http

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/names"
	"github.com/zaentrum/chino-stream/internal/play"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// The router gives its mount table and MEDIA_ROOT to the catalog client and to
// what serves: a file the catalog names by its name is served from where the
// table mounts its volume.
func TestTheRouterServesAFileByItsName(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.vtt"), []byte("WEBVTT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	katalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Zaentrum-File-Names", r.Header.Get("Zaentrum-File-Names"))
		_, _ = w.Write([]byte(`{"itemId":"i","path":"media:/a.vtt","format":"webvtt"}`))
	}))
	defer katalog.Close()
	table, err := names.NewTable(map[string]string{"media": root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(play.NameVolumes(names.DefaultTable(), "", "")) // put back after the test
	t.Cleanup(func() { storage.SetRoots(nil) })
	h, err := NewRouter(Deps{Catalog: catalog.New(katalog.URL), MediaRoot: root, SetMediaRoot: root, Volumes: table,
		FFmpegBin: "ffmpeg", FFprobeBin: "ffprobe", HLSCacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/play/subs/s.vtt", nil))
	if w.Code != http.StatusOK || w.Body.String() != "WEBVTT\n" {
		t.Errorf("%d %q", w.Code, w.Body)
	}
}
