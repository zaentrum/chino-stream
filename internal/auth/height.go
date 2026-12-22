package auth

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// The highest quality a request is held to: a person's right, a height a
// quality is named by. It is named HeightParam in all three places a request
// can carry it: the claim of the person's access token, the mark of a stream
// pass (";max_height=", inside what is signed) and the query parameter
// chino-api puts on a request it proxies. The strictest of them holds, so a
// client can only lower it. A value that is none of heights is not "no
// limit": it is the lowest of them.
const HeightParam = "max_height"

// heights are the values the right takes, the lowest first.
var heights = []int{480, 720, 1080, 2160}

// MaxHeight is the highest quality r is held to, 0 for none: its query, into
// which Middleware has put what r's credential says.
func MaxHeight(r *http.Request) int {
	limit := 0
	for _, kv := range strings.Split(r.URL.RawQuery, "&") {
		name, value, _ := strings.Cut(kv, "=")
		if unescaped(name) == HeightParam {
			limit = stricter(limit, heightOf(unescaped(value)))
		}
	}
	return limit
}

// heldToHeight is r for the handlers when its credential holds it to own (0
// for none) or its query names a height: its query names the one limit that
// holds, once, so that every playlist written from the query and every entry
// cached by it is that limit's own. r as it is with no limit.
func heldToHeight(r *http.Request, own int) *http.Request {
	limit := stricter(own, MaxHeight(r))
	if limit == 0 {
		return r
	}
	var kept []string
	for _, kv := range strings.Split(r.URL.RawQuery, "&") {
		name, _, _ := strings.Cut(kv, "=")
		if kv != "" && unescaped(name) != HeightParam {
			kept = append(kept, kv)
		}
	}
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = strings.Join(append(kept, HeightParam+"="+strconv.Itoa(limit)), "&")
	return r2
}

// unescaped is a query's name or value as it decodes, as it is where it does
// not.
func unescaped(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return s
}

// stricter is the lower of two limits, 0 being none.
func stricter(a, b int) int {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

// heightOf is the limit a mark's or a parameter's value says: one of
// heights, the lowest of them for anything else.
func heightOf(value string) int {
	if n, err := strconv.Atoi(value); err == nil && slices.Contains(heights, n) {
		return n
	}
	return heights[0]
}

// markedHeight is the limit the height marks of a pass's user part say, 0
// without one.
func markedHeight(user string) int {
	limit := 0
	for _, piece := range strings.Split(user, ";")[1:] {
		if name, value, _ := strings.Cut(piece, "="); name == HeightParam {
			limit = stricter(limit, heightOf(value))
		}
	}
	return limit
}

// claimedHeight is the limit a verified token's claim says, 0 without the
// claim. A claim that is not a number that is exactly one of heights, and
// claims that cannot be read, say the lowest of them (as chino-api reads it).
func claimedHeight(idt *oidc.IDToken) int {
	var claims map[string]json.RawMessage
	if err := idt.Claims(&claims); err != nil {
		return heights[0]
	}
	raw, ok := claims[HeightParam]
	if !ok {
		return 0
	}
	if n, ok := new(big.Rat).SetString(string(raw)); ok && n.IsInt() && n.Num().IsInt64() &&
		slices.Contains(heights, int(n.Num().Int64())) {
		return int(n.Num().Int64())
	}
	return heights[0]
}
