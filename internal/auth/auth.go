// Package auth validates Keycloak-issued JWTs. Mirrors the surface that
// chino-api's auth package exposes — the bearer either arrives in the
// Authorization header (server-to-server) or as a ?token=… query string
// (because <video src> and <img src> can't set headers).
package auth

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type Verifier struct {
	v        *oidc.IDTokenVerifier
	audience string
	enabled  bool
	signer   *Signer
}

// WithStreamSigner attaches a Signer so Middleware also accepts
// `?stream=<signed-token>` minted by chino-api. Falls back to OIDC
// when ?stream= is absent or invalid.
func (v *Verifier) WithStreamSigner(s *Signer) *Verifier {
	v.signer = s
	return v
}

func New(ctx context.Context, issuer, audience string, enabled bool) (*Verifier, error) {
	if !enabled {
		return &Verifier{enabled: false}, nil
	}
	if issuer == "" {
		return nil, errors.New("oidc issuer is empty")
	}
	// Allow the provider discovery a moderate window so transient IdP
	// blips at startup don't kill the pod.
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(dctx, issuer)
	if err != nil {
		return nil, err
	}
	// SkipClientIDCheck=true because go-oidc's built-in audience check
	// requires a single ClientID, but Keycloak issues multi-aud tokens
	// (aud=["chino-web","katalog","account"]). hasAudience below
	// scans the aud claim ourselves.
	return &Verifier{
		v:        p.Verifier(&oidc.Config{SkipClientIDCheck: true}),
		audience: audience,
		enabled:  true,
	}, nil
}

// Middleware enforces a valid JWT on every request. The bearer can be
// Authorization: Bearer <jwt>, ?token=<jwt>, or — for play routes
// proxied through chino-api — a stream pass: ?stream=<signed-token>, or
// Authorization: Stream <signed-token>, which is then copied into no
// answer (withoutCredentials). The stream token
// is preferred when present so chino-api can forward URLs unchanged
// across OIDC silent-renew cycles without renegotiating the proxy
// connection (which would kill the in-flight ffmpeg transcode). A request
// let through by a pass carries it in its context (PassOf), with the
// title its item mark holds it to. A request held to a highest quality — by
// its pass's height mark, its bearer's claim or its own max_height — reaches
// the handlers with that one limit in its query (heldToHeight, MaxHeight).
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !v.enabled {
			next.ServeHTTP(w, heldToHeight(r, 0))
			return
		}
		if v.signer != nil {
			// The pass in the header: it is the request's credential, and
			// one that does not verify is a 401 (there is no other
			// Authorization to fall back to). The handlers get the request
			// without it and without any credential of its query
			// (withoutCredentials), so that nothing they write can hold it.
			if s, ok := headerPass(r); ok {
				p, err := v.signer.VerifyPass(s)
				if err != nil {
					http.Error(w, "invalid stream pass", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, withoutCredentials(heldToHeight(r.WithContext(withPass(r.Context(), p)), p.MaxHeight)))
				return
			}
			if s := r.URL.Query().Get("stream"); s != "" {
				if p, err := v.signer.VerifyPass(s); err == nil {
					next.ServeHTTP(w, heldToHeight(r.WithContext(withPass(r.Context(), p)), p.MaxHeight))
					return
				}
				// Invalid / expired — fall through to bearer.
			}
		}
		token := bearerOrQuery(r)
		if token == "" {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		idt, err := v.v.Verify(r.Context(), token)
		if err != nil {
			// err may name the address the keys are asked at.
			log.Printf("invalid token: %v", err)
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		if v.audience != "" && !hasAudience(idt, v.audience) {
			http.Error(w, "missing audience "+v.audience, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, heldToHeight(r, claimedHeight(idt)))
	})
}

// StreamScheme is the scheme of the Authorization header that carries a
// stream pass in place of ?stream=: "Authorization: Stream <pass>", beside
// "Bearer" for an OIDC access token here and chino-api's "Bearer" and
// "Cast". As every scheme, it is matched without regard to case (RFC 9110,
// 11.1).
const StreamScheme = "Stream"

// headerPass is the pass of the request's "Authorization: Stream <pass>",
// and whether it has that header.
func headerPass(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) <= len(StreamScheme) || h[len(StreamScheme)] != ' ' || !strings.EqualFold(h[:len(StreamScheme)], StreamScheme) {
		return "", false
	}
	return strings.TrimLeft(h[len(StreamScheme)+1:], " "), true
}

// credentialParams are the query parameters that carry a credential: the
// stream pass and the OIDC access token. By their names as the query decodes
// them (%73tream is stream), as the playlist cache tells them.
var credentialParams = map[string]bool{"stream": true, "token": true}

// withoutCredentials is r, a request whose pass came in its header, for the
// handlers: without its Authorization, and its query without a stream or a
// token parameter, the rest of it spelt as it came. The playlists copy the
// query into their URIs and the handlers pass a bearer on to katalog-api;
// neither then has a credential to copy.
func withoutCredentials(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header.Del("Authorization")
	if r2.URL.RawQuery != "" {
		parts := strings.Split(r2.URL.RawQuery, "&")
		kept := parts[:0]
		for _, kv := range parts {
			k, _, _ := strings.Cut(kv, "=")
			name := k
			if u, err := url.QueryUnescape(k); err == nil {
				name = u
			}
			if !credentialParams[name] {
				kept = append(kept, kv)
			}
		}
		r2.URL.RawQuery = strings.Join(kept, "&")
	}
	return r2
}

type ctxKey int

const passKey ctxKey = 0

func withPass(ctx context.Context, p Pass) context.Context {
	return context.WithValue(ctx, passKey, p)
}

// PassOf is the stream pass the request with ctx was let through with, and
// whether it came with one (not with a bearer, nor with auth off).
func PassOf(ctx context.Context) (Pass, bool) {
	p, ok := ctx.Value(passKey).(Pass)
	return p, ok
}

// MayServe reports whether the request with ctx may be answered for the
// title itemID: always, unless its pass has an item mark (Pass.MayServe).
func MayServe(ctx context.Context, itemID string) bool {
	p, _ := PassOf(ctx)
	return p.MayServe(itemID)
}

func bearerOrQuery(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return r.URL.Query().Get("token")
}

func hasAudience(idt *oidc.IDToken, want string) bool {
	var claims struct {
		Aud any `json:"aud"`
	}
	if err := idt.Claims(&claims); err != nil {
		return false
	}
	switch a := claims.Aud.(type) {
	case string:
		return a == want
	case []any:
		for _, x := range a {
			if s, ok := x.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}
