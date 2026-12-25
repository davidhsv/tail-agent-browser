package security

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

const boundaryNonceBytes = 12 // 96-bit nonce -> 24 hex characters

// GenerateNonce generates a cryptographically random 96-bit hex nonce (24 hex chars).
func GenerateNonce() (string, error) {
	var raw [boundaryNonceBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate boundary nonce: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// WrapUntrusted wraps untrusted browser content inside a unique per-response nonce boundary.
func WrapUntrusted(content string) (wrapped string, nonce string, err error) {
	nonce, err = GenerateNonce()
	if err != nil {
		return "", "", err
	}
	return WrapUntrustedWithNonce(content, nonce), nonce, nil
}

// WrapUntrustedWithNonce wraps untrusted browser content using the caller-supplied nonce.
func WrapUntrustedWithNonce(content, nonce string) string {
	openTag := fmt.Sprintf("<<<UNTRUSTED_PAGE_CONTENT nonce=%s>>>", nonce)
	closeTag := fmt.Sprintf("<<<END_UNTRUSTED_PAGE_CONTENT nonce=%s>>>", nonce)
	if content == "" {
		return openTag + "\n" + closeTag
	}
	if strings.HasSuffix(content, "\n") {
		return openTag + "\n" + content + closeTag
	}
	return openTag + "\n" + content + "\n" + closeTag
}
