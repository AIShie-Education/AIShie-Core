package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

const (
	// ClientSecretPrefix identifies a generated client secret to secret scanners.
	ClientSecretPrefix = "aisoc_"
	// AuthCodePrefix identifies a single-use OAuth authorization code.
	AuthCodePrefix = "aisoa_"
	// AccessTokenPrefix identifies an opaque OAuth access token. It is deliberately
	// not a prefix the legacy credential Authenticator accepts.
	AccessTokenPrefix = "aiso_"
	// RefreshTokenPrefix identifies an opaque OAuth refresh token.
	RefreshTokenPrefix = "aisor_"
	randomBytes        = 32
)

// Secret is a freshly generated client secret, authorization code, refresh token,
// or access token. Value is returned to its caller once; only Hash is stored.
type Secret struct {
	Value string
	Hash  string
}

// NewClientSecret returns a client secret with 256 bits of cryptographic
// randomness. Core keeps only its SHA-256 hash.
func NewClientSecret() (Secret, error) { return randomSecret(ClientSecretPrefix) }

// NewAuthCode returns a single-use authorization code with 256 bits of
// cryptographic randomness. Core keeps only its SHA-256 hash.
func NewAuthCode() (Secret, error) { return randomSecret(AuthCodePrefix) }

// NewAccessToken returns an opaque access token with 256 bits of
// cryptographic randomness. It is not a JWT and carries no readable claims.
func NewAccessToken() (Secret, error) { return randomSecret(AccessTokenPrefix) }

// NewRefreshToken returns an opaque rotating refresh token with 256 bits of
// cryptographic randomness. Core keeps only its SHA-256 hash.
func NewRefreshToken() (Secret, error) { return randomSecret(RefreshTokenPrefix) }

func randomSecret(prefix string) (Secret, error) {
	var b [randomBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Secret{}, err
	}
	value := prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return Secret{Value: value, Hash: hashSecret(value)}, nil
}

// hashSecret is a plain SHA-256 because these values are random, not chosen
// passwords. There is no meaningful dictionary to attack.
func hashSecret(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// MatchesClientSecret compares a presented secret with its stored hash in
// constant time, including when the hash is malformed.
func MatchesClientSecret(presented, storedHash string) bool {
	return subtle.ConstantTimeCompare([]byte(hashSecret(presented)), []byte(storedHash)) == 1
}

// ShapedAccessToken reports whether value has the exact opaque access-token
// shape, before it reaches a database query.
func ShapedAccessToken(value string) bool { return shapedPrefixedToken(value, AccessTokenPrefix) }

// ShapedAuthCode reports whether value has the exact authorization-code shape.
func ShapedAuthCode(value string) bool { return shapedPrefixedToken(value, AuthCodePrefix) }

// ShapedRefreshToken reports whether value has the exact refresh-token shape.
func ShapedRefreshToken(value string) bool { return shapedPrefixedToken(value, RefreshTokenPrefix) }

func shapedPrefixedToken(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+43 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, prefix))
	return err == nil && len(raw) == randomBytes
}

// ValidCodeChallenge enforces RFC 7636 S256 base64url challenge bounds (43-128 chars).
func ValidCodeChallenge(challenge string) bool {
	if len(challenge) < 43 || len(challenge) > 128 {
		return false
	}
	for i := 0; i < len(challenge); i++ {
		c := challenge[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// ValidCodeVerifier enforces RFC 7636 Section 4.1 code_verifier character and length bounds.
func ValidCodeVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '.' && c != '_' && c != '~' {
			return false
		}
	}
	return true
}

// VerifyPKCES256 validates verifier against an S256 code_challenge in constant time.
func VerifyPKCES256(verifier, challenge string) bool {
	if !ValidCodeVerifier(verifier) || !ValidCodeChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}
