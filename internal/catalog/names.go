package catalog

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/zaentrum/chino-stream/internal/names"
)

// A file of an answer is named by its full path, or, to a client that asks for
// names and is answered them, by its volume and the path from the volume's top
// ("media:/movies/…", spec/catalog/library.md, "How a file is named"). The
// header of the answer says which it gives. A name is made a path here, by the
// client's mount table, so that every field holds a path of this container
// either way; the File beside the field says how the file was named.

// HeaderFileNames asks katalog-api for names, on a request, and says that an
// answer gives them.
const HeaderFileNames = "Zaentrum-File-Names"

// File is how the catalog named a file of an answer. The zero File is a full
// path, used as it is.
type File struct {
	// Name is the name the file came by.
	Name string
	// Fault is why the name has no path here (*names.Error: malformed, or a
	// volume that is not mounted). The field beside the File then still holds
	// the name, which nothing opens.
	Fault error
}

// Named says whether the file came by its name.
func (f File) Named() bool { return f.Name != "" }

// SetVolumes sets the mount table names are made paths by (MEDIA_VOLUMES).
// Without it the client has the default table.
func (c *Client) SetVolumes(t names.Table) { c.volumes = t }

// local makes the field value a path here when it is a name. A full path, and
// an empty field, stay.
func local(t names.Table, value *string) File {
	v := *value
	if v == "" || strings.HasPrefix(v, "/") {
		return File{}
	}
	p, err := t.Path(v)
	if err != nil {
		return File{Name: v, Fault: err}
	}
	*value = p
	return File{Name: v}
}

// named is an answer that holds files.
type named interface{ localise(names.Table) }

func (a *Asset) localise(t names.Table) { a.File = local(t, &a.Path) }

func (a *SubtitleAsset) localise(t names.Table) {
	a.File = local(t, &a.Path)
	a.StyledFile = local(t, &a.StyledPath)
}

func (a *FontAsset) localise(t names.Table) { a.File = local(t, &a.Path) }

func (p *Playback) localise(t names.Table) {
	if p.Package != nil {
		p.Package.File = local(t, &p.Package.Dir)
	}
	for i := range p.Previous {
		p.Previous[i].File = local(t, &p.Previous[i].Dir)
	}
	if p.Original != nil {
		p.Original.File = local(t, &p.Original.Path)
	}
}

func (x *ExtraPlayback) localise(t names.Table) { x.File = local(t, &x.Dir) }

// decoded makes the files of v, decoded from resp, paths here where resp says
// it gives names.
func (c *Client) decoded(resp *http.Response, v any) {
	if n, ok := v.(named); ok && resp.Header.Get(HeaderFileNames) == "1" {
		n.localise(c.volumes)
	}
}

// failed is the error of an answer that is neither 200 nor 404: the URL, the
// status and the start of the body. The body of an answer that has to do with
// names (NO_VOLUME) goes to the log alone: the error is answered on to players,
// who are told no volume and no file.
func failed(u string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.Header.Get(HeaderFileNames) != "" || bytes.Contains(body, []byte("NO_VOLUME")) {
		log.Printf("katalog-api %s: %d %s", u, resp.StatusCode, body)
		return fmt.Errorf("katalog-api %s: %d", u, resp.StatusCode)
	}
	return fmt.Errorf("katalog-api %s: %d %s", u, resp.StatusCode, string(body))
}
