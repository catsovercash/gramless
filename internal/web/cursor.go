package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"gramless/internal/instagram"
)

func newCursorKey() [32]byte {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic("unable to generate pagination key: " + err.Error())
	}
	return key
}

// Bind pagination links to the profile for which Instagram issued the cursor.
func (s *site) signCursor(username, cursor string) string {
	mac := hmac.New(sha256.New, s.cursorKey[:])
	_, _ = mac.Write([]byte(username + ":" + cursor))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *site) readCursor(username, token string) string {
	signature, cursor, ok := strings.Cut(token, ".")
	if !ok || !instagram.ValidCursor(cursor) ||
		!hmac.Equal([]byte(signature), []byte(s.signCursor(username, cursor))) {
		return ""
	}
	return cursor
}
