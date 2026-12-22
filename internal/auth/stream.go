package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// Signer verifies short-lived signed stream tokens that chino-api mints
// for <video src> URLs. Same format and shared HMAC key as chino-api's
// auth.Signer — when STREAM_SIGNING_KEY differs between the two
// services, URLs minted at chino-api won't validate here and the
// player falls back to the OIDC bearer.
//
// Token format: base64url(userID|expUnix) "." base64url(HMAC-SHA256).
type Signer struct {
	key []byte
}

func NewSigner(keyB64 string) (*Signer, error) {
	if keyB64 == "" {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate stream key: %w", err)
		}
		log.Printf("WARN: STREAM_SIGNING_KEY unset; generated ephemeral key (tokens from chino-api won't validate)")
		return &Signer{key: key}, nil
	}
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return nil, fmt.Errorf("decode STREAM_SIGNING_KEY (must be base64): %w", err)
	}
	if len(key) < 16 {
		return nil, errors.New("STREAM_SIGNING_KEY must be at least 16 bytes (base64-decoded)")
	}
	return &Signer{key: key}, nil
}

// Verify mirrors chino-api/internal/auth.(*Signer).Verify, but for reading
// the signature strictly: its last character carries two bits the MAC has
// none of, which a lenient decoder ignores, so four spellings of one MAC
// would verify. Only the one chino-api writes (RawURLEncoding, those bits
// zero) does.
func (s *Signer) Verify(token string) (userID string, err error) {
	dot := strings.IndexByte(token, '.')
	if dot < 1 || dot == len(token)-1 {
		return "", errors.New("malformed stream token")
	}
	payload, sig := token[:dot], token[dot+1:]
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	expected := mac.Sum(nil)
	got, decErr := base64.RawURLEncoding.Strict().DecodeString(sig)
	if decErr != nil || !hmac.Equal(expected, got) {
		return "", errors.New("invalid stream token signature")
	}
	body, decErr := base64.RawURLEncoding.DecodeString(payload)
	if decErr != nil {
		return "", errors.New("malformed stream token payload")
	}
	pipe := strings.IndexByte(string(body), '|')
	if pipe < 1 {
		return "", errors.New("malformed stream token payload (no separator)")
	}
	userID = string(body[:pipe])
	expUnix, parseErr := strconv.ParseInt(string(body[pipe+1:]), 10, 64)
	if parseErr != nil {
		return "", errors.New("malformed stream token expiry")
	}
	if time.Now().Unix() > expUnix {
		return "", errors.New("stream token expired")
	}
	return userID, nil
}

// ItemMark is the name of the mark that holds a pass to one title: the user
// part of such a pass holds ";item=<the title's id>", in the syntax of
// chino-api's other marks (";libraries=", ";max_height=", ";max_rating=",
// ";cast="): a ";", the mark's name, "=" and a value that holds no ";".
// chino-api refuses a ";" in a subject, so the user part's first piece is
// the account's id and every piece after a ";" is a mark.
const ItemMark = "item"

// Pass is what a verified stream pass carries here: its user part, as
// Verify returns it, and whether an item mark holds it to one title (Held)
// and which (Item). A pass whose user part has more than one item mark, or
// one with no value, is held to no title at all: it opens no route.
type Pass struct {
	User string
	Item string
	Held bool
	// MaxHeight is the highest quality its height mark holds it to
	// (height.go), 0 for none.
	MaxHeight int
}

// MayServe reports whether the pass opens a route of the title itemID: any
// title for a pass without an item mark, only the one its mark names, byte
// for byte, for a pass with one.
func (p Pass) MayServe(itemID string) bool {
	return !p.Held || p.Item != "" && p.Item == itemID
}

// VerifyPass is Verify with the item and height marks the pass's user part
// carries.
func (s *Signer) VerifyPass(token string) (Pass, error) {
	user, err := s.Verify(token)
	if err != nil {
		return Pass{}, err
	}
	item, held := itemOf(user)
	return Pass{User: user, Item: item, Held: held, MaxHeight: markedHeight(user)}, nil
}

// itemOf is the title the item mark of the user part user names, and
// whether it has one. Two item marks, or one without a value, hold it to
// none ("", true).
func itemOf(user string) (item string, held bool) {
	pieces := strings.Split(user, ";")
	n := 0
	for _, piece := range pieces[1:] {
		name, value, _ := strings.Cut(piece, "=")
		if name != ItemMark {
			continue
		}
		n++
		item = value
	}
	if n != 1 {
		item = ""
	}
	return item, n > 0
}
