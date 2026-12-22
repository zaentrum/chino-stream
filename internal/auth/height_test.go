package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// signingIssuer is an identity provider that signs: its discovery, its key,
// and a bearer mint for a token with the claims given beside the usual ones.
func signingIssuer(t *testing.T) (issuer string, bearer func(claims string) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks",
				"authorization_endpoint": srv.URL + "/auth", "token_endpoint": srv.URL + "/token",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
				"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(claims string) string {
		all := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte("{"+claims+"}"), &all); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]any{"iss": srv.URL, "sub": "user-1", "aud": "chino-web",
			"exp": time.Now().Add(time.Hour).Unix()} {
			all[name], _ = json.Marshal(v)
		}
		payload, err := json.Marshal(all)
		if err != nil {
			t.Fatal(err)
		}
		signed := b64([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64(payload)
		sum := sha256.Sum256([]byte(signed))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return signed + "." + b64(sig)
	}
}

// handled is what the handlers get of a request through v: its limit and its
// query.
func handled(t *testing.T, v *Verifier, url, authorization string) (int, string) {
	t.Helper()
	limit, query, code := -1, "", 0
	r := httptest.NewRequest(http.MethodGet, url, nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	v.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		limit, query = MaxHeight(r), r.URL.RawQuery
	})).ServeHTTP(w, r)
	if code = w.Code; code != http.StatusOK {
		t.Fatalf("%s: %d %s", url, code, w.Body)
	}
	return limit, query
}

func verifier(t *testing.T) (*Verifier, func(string) string) {
	t.Helper()
	issuer, bearer := signingIssuer(t)
	v, err := New(context.Background(), issuer, "chino-web", true)
	if err != nil {
		t.Fatal(err)
	}
	return v.WithStreamSigner(signer(t)), bearer
}

// A bearer's max_height claim holds its request: a number that is exactly one
// of the four heights; anything else there is the lowest; no claim, no limit.
// (highest quality)
func TestTheBearersClaimLimitsTheRequest(t *testing.T) {
	v, bearer := verifier(t)
	for claims, want := range map[string]int{
		`"name":"a"`:               0,
		`"max_height":480`:         480,
		`"max_height":720`:         720,
		`"max_height":1080`:        1080,
		`"max_height":2160`:        2160,
		`"max_height":1080.0`:      1080,
		`"max_height":1.08e3`:      1080,
		`"max_height":1080.000001`: 480,
		`"max_height":1000`:        480,
		`"max_height":0`:           480,
		`"max_height":-1`:          480,
		`"max_height":"1080"`:      480,
		`"max_height":null`:        480,
		`"max_height":[1080]`:      480,
		`"max_height":true`:        480,
		`"Max_Height":720`:         0,
	} {
		tok := bearer(claims)
		for how, got := range map[string]int{
			"header": first(handled(t, v, "/x?a=1", "Bearer "+tok)),
			"query":  first(handled(t, v, "/x?token="+tok, "")),
		} {
			if got != want {
				t.Errorf("{%s} in the %s: %d, want %d", claims, how, got, want)
			}
		}
	}
}

func first(n int, _ string) int { return n }

// A pass's height mark holds its request, whether the pass is in ?stream= or
// in its header: the client leaves nothing out of what is signed. (highest
// quality)
func TestAPassesMarkLimitsTheRequest(t *testing.T) {
	v, _ := verifier(t)
	for user, want := range map[string]int{
		"user-1":                 0,
		"user-1;max_rating=16":   0,
		"user-1;max_height=1080": 1080,
		"user-1;libraries=a;max_height=720;max_rating=16": 720,
		"user-1;cast=4;item=x;max_height=480":             480,
		"user-1;max_height=1000":                          480,
		"user-1;max_height=":                              480,
		"user-1;max_height":                               480,
		"user-1;max_height=2160;max_height=720":           720,
		"max_height=720":                                  0, // the account's id
	} {
		pass := mint(t, user, time.Now().Add(time.Hour))
		if got, _ := handled(t, v, "/x?stream="+pass, ""); got != want {
			t.Errorf("%q in ?stream=: %d, want %d", user, got, want)
		}
		if got, _ := handled(t, v, "/x", "Stream "+pass); got != want {
			t.Errorf("%q in the header: %d, want %d", user, got, want)
		}
	}
}

// The request's own max_height only lowers what its credential says, and the
// handlers get one max_height, the limit, after the rest of the query as it
// came: what is written from the query and cached by it is the limit's own.
// (highest quality)
func TestTheQueryNamesTheOneLimit(t *testing.T) {
	v, bearer := verifier(t)
	marked := mint(t, "user-1;max_height=1080", time.Now().Add(time.Hour))
	plain := mint(t, "user-1", time.Now().Add(time.Hour))
	off, err := New(context.Background(), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		v    *Verifier
		url  string
		auth string
		want int
		kept string
	}{
		{"no limit: the query as it came", v, "/x?caps=avc&b=%20&stream=" + plain, "", 0, "caps=avc&b=%20&stream=" + plain},
		{"a pass, unnamed in the query", v, "/x?caps=avc&stream=" + marked, "", 1080, "caps=avc&stream=" + marked + "&max_height=1080"},
		{"a higher one does not raise it", v, "/x?max_height=2160&stream=" + marked, "", 1080, "stream=" + marked + "&max_height=1080"},
		{"a lower one lowers it", v, "/x?max_height=480&stream=" + marked, "", 480, "stream=" + marked + "&max_height=480"},
		{"an escaped name counts, and goes", v, "/x?max%5Fheight=720&stream=" + marked, "", 720, "stream=" + marked + "&max_height=720"},
		{"a broken one is the lowest", v, "/x?max_height=&stream=" + marked, "", 480, "stream=" + marked + "&max_height=480"},
		{"one with a semicolon is broken", v, "/x?max_height=2160;a&stream=" + marked, "", 480, "stream=" + marked + "&max_height=480"},
		{"a header pass, its credentials gone", v, "/x?a=1&stream=s", "Stream " + marked, 1080, "a=1&max_height=1080"},
		{"a bearer", v, "/x?max_height=2160", "Bearer " + bearer(`"max_height":720`), 720, "max_height=720"},
		{"a bearer without the claim", v, "/x?max_height=1080", "Bearer " + bearer(`"name":"a"`), 1080, "max_height=1080"},
		{"auth off: the query's alone", off, "/x?max_height=2160&max_height=720&a=1", "", 720, "a=1&max_height=720"},
		{"auth off, none", off, "/x?a=1", "", 0, "a=1"},
	}
	for _, tc := range cases {
		got, query := handled(t, tc.v, tc.url, tc.auth)
		if got != tc.want || query != tc.kept {
			t.Errorf("%s: %d %q, want %d %q", tc.name, got, query, tc.want, tc.kept)
		}
	}
}
