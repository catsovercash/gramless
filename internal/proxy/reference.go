package proxy

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	maxMediaURLBytes     = 8192
	maxDownloadNameBytes = 64
	referenceTTL         = 20 * time.Minute
	referencePrefix      = "/proxy?ref="
)

var downloadNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type mediaReference struct {
	target       *url.URL
	preview      bool
	downloadName string
}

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
	return h.issueReference(raw, preview, "", time.Time{})
}

// ReferenceUntil issues a playback link that may expire before the normal lifetime.
func (h *Handler) ReferenceUntil(raw string, until time.Time) string {
	return h.issueReference(raw, false, "", until)
}

// DownloadReference issues a same-origin attachment link with a filename stem.
func (h *Handler) DownloadReference(raw, name string) string {
	if !downloadNamePattern.MatchString(name) {
		return ""
	}
	return h.issueReference(raw, false, name, time.Time{})
}

func (h *Handler) issueReference(raw string, preview bool, downloadName string, until time.Time) string {
	if !h.AcceptTarget(raw) {
		return ""
	}
	expires := h.now().Add(referenceTTL)
	if !until.IsZero() && until.Before(expires) {
		expires = until
	}
	payload := binary.BigEndian.AppendUint64(nil, uint64(expires.Unix()))
	var mode byte
	if preview {
		mode = 1
	}
	payload = append(append(payload, mode), raw...)
	if downloadName != "" {
		// A parsed URL cannot contain a literal NUL.
		payload = append(append(payload, 0), downloadName...)
	}
	nonce := make([]byte, h.references.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	sealed := h.references.Seal(nonce, nonce, payload, nil)
	return referencePrefix + base64.RawURLEncoding.EncodeToString(sealed)
}

func (h *Handler) openReference(ref string) mediaReference {
	nonceSize := h.references.NonceSize()
	maxSize := nonceSize + h.references.Overhead() + 9 + maxMediaURLBytes + 1 + maxDownloadNameBytes
	if len(ref) > base64.RawURLEncoding.EncodedLen(maxSize) {
		return mediaReference{}
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(ref)
	if err != nil || len(sealed) < nonceSize {
		return mediaReference{}
	}
	payload, err := h.references.Open(nil, sealed[:nonceSize], sealed[nonceSize:], nil)
	if err != nil || len(payload) <= 9 || h.now().Unix() >= int64(binary.BigEndian.Uint64(payload)) {
		return mediaReference{}
	}
	raw, name, download := strings.Cut(string(payload[9:]), "\x00")
	target, err := url.Parse(raw)
	preview := payload[8] == 1
	if err != nil || !allowed(target) || len(raw) > maxMediaURLBytes ||
		(download && (preview || !downloadNamePattern.MatchString(name))) {
		return mediaReference{}
	}
	return mediaReference{target: target, preview: preview, downloadName: name}
}
