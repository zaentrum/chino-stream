package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const title = "5ab5ab00-0000-4000-8000-000000000001"

// A pass's item mark is read from its user part as chino-api writes its
// marks: the piece after a ";" named item, wherever it stands among the
// others. Without one the pass is held to no title; with two, or one with
// no value, it is held to none at all. (#8)
func TestVerifyPassReadsTheItemMark(t *testing.T) {
	cases := []struct {
		user, item string
		held       bool
	}{
		{"user-1", "", false},
		{"user-1;max_rating=16", "", false},
		{"sender-1;cast=42;libraries=a,b;max_height=1080;max_rating=16", "", false},
		{"sender-1;cast=42;item=" + title + ";libraries=a,b;max_height=1080;max_rating=16", title, true},
		{"sender-1;cast=42;max_rating=16;item=" + title, title, true},
		{"sender-1;item=" + title, title, true},
		{"sender-1;cast=42;item=", "", true},
		{"sender-1;cast=42;item", "", true},
		{"sender-1;cast=42;item=" + title + ";item=" + title, "", true},
		{"sender-1;cast=42;item=" + title + ";item=other", "", true},
		// Not the mark: another name, the name in the account's id.
		{"sender-1;items=" + title, "", false},
		{"sender-1;Item=" + title, "", false},
		{"item=" + title, "", false},
	}
	for _, tc := range cases {
		p, err := signer(t).VerifyPass(mint(t, tc.user, time.Now().Add(time.Hour)))
		if err != nil || p.User != tc.user || p.Item != tc.item || p.Held != tc.held {
			t.Errorf("VerifyPass(%q): %+v, %v; want item %q held %v", tc.user, p, err, tc.item, tc.held)
		}
	}
	if _, err := signer(t).VerifyPass(mint(t, "sender-1;item="+title, time.Now().Add(-time.Minute))); err == nil {
		t.Error("an expired marked pass verified")
	}
}

// A marked pass serves its own title alone, byte for byte; an unmarked one
// any; one held to none, none. (#8)
func TestMayServeComparesTheWholeId(t *testing.T) {
	held := Pass{Item: title, Held: true}
	for id, want := range map[string]bool{
		title: true, "5AB5AB00-0000-4000-8000-000000000001": false, title[:8]: false, title + "0": false,
		"x" + title: false, "": false, " " + title: false,
	} {
		if got := held.MayServe(id); got != want {
			t.Errorf("held to the title, MayServe(%q) = %v", id, got)
		}
	}
	if !(Pass{}).MayServe("anything") || (Pass{Held: true}).MayServe("") || (Pass{Held: true}).MayServe(title) {
		t.Error("an unmarked pass, or one held to none")
	}
	if !MayServe(context.Background(), title) {
		t.Error("a request without a pass")
	}
}

// The middleware takes a pass from "Authorization: Stream <pass>" as from
// ?stream=, puts it in the request's context, and hands the handlers a
// request without the header and without a stream or a token parameter,
// the rest of the query spelt as it came. A pass in ?stream= leaves the
// request as it came. (#8)
func TestMiddlewareTakesThePassFromTheHeader(t *testing.T) {
	v := (&Verifier{enabled: true}).WithStreamSigner(signer(t))
	var got *http.Request
	h := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r }))
	p := mint(t, "sender-1;cast=42;item="+title, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/api/play/x/master.m3u8?caps=avc,aac&stream=junk&%73tream=junk&token=junk&q=high&t=12&streams=1", nil)
	req.Header.Set("Authorization", "Stream "+p)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if got == nil {
		t.Fatalf("the header pass was refused: %d %q", w.Code, w.Body)
	}
	if got.URL.RawQuery != "caps=avc,aac&q=high&t=12&streams=1" || got.Header.Get("Authorization") != "" {
		t.Errorf("the handlers got %q, Authorization %q", got.URL.RawQuery, got.Header.Get("Authorization"))
	}
	if pass, ok := PassOf(got.Context()); !ok || pass.Item != title || !pass.Held {
		t.Errorf("the pass in the context: %+v %v", pass, ok)
	}
	if req.URL.RawQuery == got.URL.RawQuery || req.Header.Get("Authorization") == "" {
		t.Error("the caller's request was changed")
	}

	got = nil
	req = httptest.NewRequest(http.MethodGet, "/api/play/x/master.m3u8?stream="+p+"&q=high", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got == nil || got.URL.RawQuery != "stream="+p+"&q=high" {
		t.Fatalf("?stream=: %v", got)
	}
	if pass, ok := PassOf(got.Context()); !ok || pass.Item != title {
		t.Errorf("?stream=, the pass in the context: %+v %v", pass, ok)
	}

	for _, header := range []string{"Stream " + p[:len(p)-2] + "AA", "Stream", "Stream ", "Streamx " + p} {
		got = nil
		req := httptest.NewRequest(http.MethodGet, "/api/play/x/master.m3u8?stream="+p, nil)
		req.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		valid := header == "Stream" || header == "Streamx "+p
		if valid {
			// No Stream header: the ?stream= pass is taken as before.
			if got == nil {
				t.Errorf("%q beside a valid ?stream=: %d", header, w.Code)
			}
			continue
		}
		if got != nil || w.Code != http.StatusUnauthorized {
			t.Errorf("%q: %d, the handler ran: %v", header, w.Code, got != nil)
		}
	}
}
