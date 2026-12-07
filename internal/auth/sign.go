package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	SigningVersion = "AQCLI1"
	NonceByteLen   = 16
)

// GenerateKeyPair creates a fresh Ed25519 key pair using crypto/rand.
func GenerateKeyPair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// EncodeBase64URL encodes bytes as unpadded base64url.
func EncodeBase64URL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeBase64URL decodes an unpadded base64url string.
func DecodeBase64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
}

// GenerateNonce generates 16 random bytes encoded as unpadded base64url.
func GenerateNonce() (string, error) {
	buf := make([]byte, NonceByteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return EncodeBase64URL(buf), nil
}

// GenerateUUIDv4 generates a random RFC 4122 version 4 UUID string.
func GenerateUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// BodySHA256Hex returns the lowercase hex SHA-256 digest of raw body bytes.
func BodySHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// SigningString constructs the canonical AQCLI1 signing string:
// AQCLI1\nMETHOD\nPATH\nHEX(SHA256(BODY))\nTIME\nNONCE\nDEVICE
func SigningString(method, path string, body []byte, unixTime int64, nonce, device string) string {
	return strings.Join([]string{
		SigningVersion,
		strings.ToUpper(method),
		path,
		BodySHA256Hex(body),
		strconv.FormatInt(unixTime, 10),
		nonce,
		device,
	}, "\n")
}

// SignRequest signs an HTTP request according to §3.2 and returns the base64url signature
// along with the canonical signing string.
func SignRequest(priv ed25519.PrivateKey, method, path string, body []byte, unixTime int64, nonce, device string) (string, string) {
	canonical := SigningString(method, path, body, unixTime, nonce, device)
	sig := ed25519.Sign(priv, []byte(canonical))
	return EncodeBase64URL(sig), canonical
}

// VerifySignature verifies a base64url Ed25519 request signature.
func VerifySignature(pub ed25519.PublicKey, method, path string, body []byte, unixTime int64, nonce, device, sigB64 string) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := DecodeBase64URL(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	canonical := SigningString(method, path, body, unixTime, nonce, device)
	return ed25519.Verify(pub, []byte(canonical), sig)
}

// PairingCode computes the first 8 lowercase hex characters of
// SHA256(raw_32_byte_public_key || utf8(request_id)).
func PairingCode(pub ed25519.PublicKey, requestID string) string {
	h := sha256.New()
	h.Write(pub)
	h.Write([]byte(requestID))
	return hex.EncodeToString(h.Sum(nil))[:8]
}

// EncodePrivateKey encodes the 32-byte Ed25519 seed as unpadded base64url.
func EncodePrivateKey(priv ed25519.PrivateKey) string {
	return EncodeBase64URL(priv.Seed())
}

// DecodePrivateKey decodes a base64url-encoded 32-byte Ed25519 seed (or 64-byte key).
func DecodePrivateKey(encoded string) (ed25519.PrivateKey, error) {
	raw, err := DecodeBase64URL(encoded)
	if err != nil {
		return nil, errors.New("invalid private key encoding")
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, errors.New("invalid private key length")
	}
}
