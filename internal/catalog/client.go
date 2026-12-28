// Package catalog is a thin HTTP client to the catalog API — the read
// side of the CQRS split. chino-stream calls it to map item_id → file path
// instead of querying the Postgres catalog directly.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/zaentrum/chino-stream/internal/names"
)

// ErrNotFound mirrors katalog-api's 404 — the item exists or it doesn't have
// an asset row; either way the caller treats it as "missing".
var ErrNotFound = errors.New("item has no playback asset")

// Client targets a katalog-api base URL (typically the in-cluster Service).
// It carries no per-user state — the caller passes the user's Bearer token
// into each call so katalog-api can apply per-tenant visibility.
type Client struct {
	baseURL string
	http    *http.Client
	volumes names.Table // what a name's volume is here (names.go)
}

// New constructs a client. baseURL example: http://katalog-api.zaentrum.svc.cluster.local
func New(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 5 * time.Second},
		volumes: names.DefaultTable(),
	}
}

// Asset is the wire shape returned by katalog-api /api/v1/items/{id}/asset.
type Asset struct {
	Path      string `json:"path"`
	File      File   `json:"-"` // how Path was named (names.go)
	IsPrimary bool   `json:"isPrimary"`
}

// SubtitleAsset mirrors katalog-api /api/v1/subtitles/{id}/asset for
// resolving a sidecar subtitle id into the on-disk .vtt path on the
// packages PVC. Format defaults to "webvtt" but srt / ass / mov_text
// values are possible; if non-vtt is ever returned, the caller should
// transmux via ffmpeg before serving.
type SubtitleAsset struct {
	ItemID string `json:"itemId"`
	Path   string `json:"path"`
	Format string `json:"format,omitempty"`
	Lang   string `json:"lang,omitempty"`
	// StyledPath and StyledFormat are the styled original the package keeps
	// beside the subtitle's file (an ASS or an SSA script, format "ass"),
	// for a player that draws styles; empty for a subtitle without one.
	StyledPath   string `json:"styledPath,omitempty"`
	StyledFormat string `json:"styledFormat,omitempty"`
	// How Path and StyledPath were named (names.go).
	File       File `json:"-"`
	StyledFile File `json:"-"`
}

// FontAsset mirrors katalog-api /api/v1/fonts/{id}/asset: a font file of the
// package an item plays (from the item detail's fonts[]), which a player
// that draws styled subtitles loads. Format is ttf, otf, ttc, woff or
// woff2, empty for bytes that are none of them.
type FontAsset struct {
	ItemID string `json:"itemId"`
	Path   string `json:"path"`
	File   File   `json:"-"` // how Path was named (names.go)
	Format string `json:"format,omitempty"`
}

// FontAssetByID fetches a font's file by its id. Returns ErrNotFound for
// unknown ids, and from a katalog-api without fonts.
func (c *Client) FontAssetByID(ctx context.Context, fontID, bearer string) (FontAsset, error) {
	var a FontAsset
	err := c.getJSON(ctx, fmt.Sprintf("/api/v1/fonts/%s/asset", url.PathEscape(fontID)), bearer, &a)
	return a, err
}

// SubtitleAssetByID fetches the subtitle metadata for a sidecar id.
// Returns ErrNotFound for unknown ids.
func (c *Client) SubtitleAssetByID(ctx context.Context, subID, bearer string) (SubtitleAsset, error) {
	u := fmt.Sprintf("%s/api/v1/subtitles/%s/asset", c.baseURL, url.PathEscape(subID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return SubtitleAsset{}, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(HeaderFileNames, "1")
	resp, err := c.http.Do(req)
	if err != nil {
		return SubtitleAsset{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var a SubtitleAsset
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			return SubtitleAsset{}, fmt.Errorf("decode: %w", err)
		}
		c.decoded(resp, &a)
		return a, nil
	case http.StatusNotFound:
		return SubtitleAsset{}, ErrNotFound
	default:
		return SubtitleAsset{}, failed(u, resp)
	}
}

// PrimaryAssetPath fetches the playback asset path for an item. The bearer
// is the OIDC token the caller received from the end user; katalog-api's
// audience allowlist includes the *-web-beta clients so it validates.
func (c *Client) PrimaryAssetPath(ctx context.Context, itemID, bearer string) (string, error) {
	a, err := c.PrimaryAsset(ctx, itemID, bearer)
	if err != nil {
		return "", err
	}
	return a.Path, nil
}

// PrimaryAsset is the full shape: the path, how it was named, isPrimary.
func (c *Client) PrimaryAsset(ctx context.Context, itemID, bearer string) (Asset, error) {
	var a Asset
	err := c.getJSON(ctx, fmt.Sprintf("/api/v1/items/%s/asset", url.PathEscape(itemID)), bearer, &a)
	return a, err
}

// Playback is katalog-api's /api/v1/items/{id}/playback: where an item plays
// from. Package is the package that plays — the item's current version in
// the library, else the folder of its packaged asset (a package from before
// the library) — nil when it has none, as a series never has. Previous are
// its superseded versions not removed yet, the one superseded last first: a
// session started on one of them is served from it to its end. Original is
// the file it was taken in from, nil once that is retired.
type Playback struct {
	ItemID string `json:"itemId"`
	Type   string `json:"type"`
	// CoveredBy is set on an episode held in another episode's file (one
	// file, several episodes): the id of that episode, the holder, whose
	// package, previous versions and original these are. "" for every
	// other item.
	CoveredBy string       `json:"coveredBy"`
	Package   *PackageRef  `json:"package"`
	Previous  []PackageRef `json:"previous"`
	Original  *Original    `json:"original"`
	// PictureArea is where the item's picture is in its frame, as the
	// analyzer measured it (a covered episode's is its holder's, as its
	// package is); nil when katalog-api answers none: unknown, measured of
	// another file, or the whole frame.
	PictureArea *PictureArea `json:"pictureArea,omitempty"`
	// OriginalLanguage is the language the item was made in, an ISO 639-2
	// code (an episode's is its series'); "" when katalog-api says none, as
	// one from before the field does.
	OriginalLanguage string `json:"originalLanguage,omitempty"`
}

// PictureArea is the rectangle of a title's frame its picture fills where the
// video keeps black bars in the frame - a wider picture letterboxed in a 16:9
// frame (1920x804 at y=138 of 1920x1080), a narrower one pillarboxed - in
// pixels of the frame the analyzer measured (FrameWidth x FrameHeight): the
// union of the picture over the whole title.
type PictureArea struct {
	FrameWidth  int `json:"frameWidth"`
	FrameHeight int `json:"frameHeight"`
	X           int `json:"x"`
	Y           int `json:"y"`
	Width       int `json:"width"`
	Height      int `json:"height"`
}

// PackageRef is one package folder and the record it is read by. VersionID
// is "" (null on the wire) for a package from before the library, which is
// read by its manifest.json and has nothing to pin a session to;
// CompletedAt is zero where katalog-api omits it (a previous version, a
// package from before the library).
type PackageRef struct {
	VersionID   string    `json:"versionId"`
	Dir         string    `json:"dir"`
	File        File      `json:"-"`      // how Dir was named (names.go)
	Record      string    `json:"record"` // "package.json" | "manifest.json"
	CompletedAt time.Time `json:"completedAt"`
}

// Original is the file an item was taken in from; SourceID is "" before the
// library.
type Original struct {
	Path     string `json:"path"`
	File     File   `json:"-"` // how Path was named (names.go)
	SourceID string `json:"sourceId"`
}

// ExtraPlayback is katalog-api's /api/v1/extras/{extraId}/playback: where a
// packaged extra's package is, the title it belongs to (ItemID), and where
// its picture is in its frame (nil for none, as an item's).
type ExtraPlayback struct {
	ExtraID     string       `json:"extraId"`
	ItemID      string       `json:"itemId"`
	Dir         string       `json:"dir"`
	File        File         `json:"-"`      // how Dir was named (names.go)
	Record      string       `json:"record"` // "package.json" | "manifest.json"
	PackagedAt  time.Time    `json:"packagedAt"`
	PictureArea *PictureArea `json:"pictureArea,omitempty"`
}

// Playback asks katalog-api where the item itemID plays from. ErrNotFound:
// the catalog has no such item. No bearer: the route trusts the cluster
// network, as /asset does.
func (c *Client) Playback(ctx context.Context, itemID string) (Playback, error) {
	var p Playback
	err := c.getJSON(ctx, fmt.Sprintf("/api/v1/items/%s/playback", url.PathEscape(itemID)), "", &p)
	return p, err
}

// ExtraPlayback asks katalog-api where the package of the extra extraID is.
// ErrNotFound: no such extra, or one not packaged or removed.
func (c *Client) ExtraPlayback(ctx context.Context, extraID string) (ExtraPlayback, error) {
	var x ExtraPlayback
	err := c.getJSON(ctx, fmt.Sprintf("/api/v1/extras/%s/playback", url.PathEscape(extraID)), "", &x)
	return x, err
}

// PackagedIDs asks katalog-api for the ids of the movies and episodes that
// have a package.
func (c *Client) PackagedIDs(ctx context.Context) ([]string, error) {
	var out struct {
		IDs []string `json:"ids"`
	}
	if err := c.getJSON(ctx, "/api/v1/packaged-ids", "", &out); err != nil {
		return nil, err
	}
	if out.IDs == nil {
		out.IDs = []string{}
	}
	return out.IDs, nil
}

// getJSON GETs path from katalog-api and decodes its JSON answer into v:
// ErrNotFound on a 404, an error naming the URL, status and the start of the
// body on any other failure.
func (c *Client) getJSON(ctx context.Context, path, bearer string, v any) error {
	u := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(HeaderFileNames, "1")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			return fmt.Errorf("decode %s: %w", u, err)
		}
		c.decoded(resp, v)
		return nil
	case http.StatusNotFound:
		return ErrNotFound
	default:
		return failed(u, resp)
	}
}
