package proxy

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"net/url"
	"time"
)

const (
	maxMediaURLBytes = 8192
	referenceTTL     = 20 * time.Minute
	referencePrefix  = "/proxy?ref="
)

func newReferenceCipher() cipher.AEAD {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic(err)
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

// Reference issues a same-origin link for a URL obtained from the provider.
func (h *Handler) Reference(raw string, preview bool) string {
	if !IsAllowedURL(raw) {
		return ""
	}
	payload := binary.BigEndian.AppendUint64(nil, uint64(h.now().Add(referenceTTL).Unix()))
	var mode byte
	if preview {
		mode = 1
	}
	payload = append(append(payload, mode), raw...)
	nonce := make([]byte, h.references.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	sealed := h.references.Seal(nonce, nonce, payload, nil)
	return referencePrefix + base64.RawURLEncoding.EncodeToString(sealed)
}

func (h *Handler) openReference(ref string) (*url.URL, bool) {
	nonceSize := h.references.NonceSize()
	maxSize := nonceSize + h.references.Overhead() + 9 + maxMediaURLBytes
	if len(ref) > base64.RawURLEncoding.EncodedLen(maxSize) {
		return nil, false
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(ref)
	if err != nil || len(sealed) < nonceSize {
		return nil, false
	}
	payload, err := h.references.Open(nil, sealed[:nonceSize], sealed[nonceSize:], nil)
	if err != nil || len(payload) <= 9 || h.now().Unix() >= int64(binary.BigEndian.Uint64(payload)) {
		return nil, false
	}
	target, err := url.Parse(string(payload[9:]))
	if err != nil || !allowed(target) {
		return nil, false
	}
	return target, payload[8] == 1
}
