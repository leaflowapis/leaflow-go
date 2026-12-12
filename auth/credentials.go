// Package auth provides RFC 7523 Ed25519 JWT-Bearer authentication for Leaflow
// project service accounts, using only the Go standard library.
package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// DefaultTokenURI is the hosted RFC 7523 token endpoint.
	DefaultTokenURI = "https://account.leaflow.cloud/api/v1/oauth/token"

	// GrantTypeJWTBearer is the OAuth 2.0 RFC 7523 grant type accepted by IAM.
	GrantTypeJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"

	// EnvCredentials accepts a path to a service account JSON file, an inline
	// JSON object, or a Base64/Base64URL-encoded JSON object.
	EnvCredentials = "LEAFLOW_CREDENTIALS"

	// EnvCredentialsBase64 accepts a Base64/Base64URL-encoded service account JSON object.
	EnvCredentialsBase64 = "LEAFLOW_CREDENTIALS_BASE64"

	// Split environment variables allow authenticating without a credentials
	// JSON file (for example with user-uploaded Ed25519 keys or secret managers).
	EnvServiceAccountID         = "LEAFLOW_SERVICE_ACCOUNT_ID"
	EnvServiceAccountKeyID      = "LEAFLOW_SERVICE_ACCOUNT_KEY_ID"
	EnvServiceAccountPrivateKey = "LEAFLOW_SERVICE_ACCOUNT_PRIVATE_KEY"
	EnvTokenURI                 = "LEAFLOW_TOKEN_URI"

	defaultAssertionLifetime = 60 * time.Second
	maxAssertionLifetime     = 5 * time.Minute
)

var (
	// ErrNoCredentials is returned by LoadCredentialsFromEnv when no supported
	// environment variable is configured.
	ErrNoCredentials = errors.New("leaflow auth: no service account credentials configured in environment")

	// ErrInvalidCredentials indicates malformed or incomplete service account credentials.
	ErrInvalidCredentials = errors.New("leaflow auth: invalid service account credentials")

	// ErrRejected indicates IAM rejected the signed JWT assertion (401).
	ErrRejected = errors.New("leaflow auth: service account credentials rejected")

	// ErrRateLimited indicates IAM rate-limited the token exchange (429).
	ErrRateLimited = errors.New("leaflow auth: service account token exchange rate limited")

	// ErrExchangeFailed indicates a transport or unexpected HTTP failure during token exchange.
	ErrExchangeFailed = errors.New("leaflow auth: token exchange failed")
)

// Credentials holds the fields emitted when creating a generated service account
// key in Leaflow IAM, or constructed from an externally generated Ed25519 key pair.
type Credentials struct {
	Type             string `json:"type,omitempty"`
	ProjectID        string `json:"project_id,omitempty"`
	ServiceAccountID string `json:"service_account_id"`
	Name             string `json:"name,omitempty"`
	KeyID            string `json:"key_id"`
	Algorithm        string `json:"algorithm,omitempty"`
	PrivateKey       string `json:"private_key"`
	TokenURI         string `json:"token_uri,omitempty"`
}

// ParseCredentials parses service account credentials from raw JSON or
// Base64/Base64URL-encoded JSON.
func ParseCredentials(raw []byte) (*Credentials, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidCredentials)
	}

	payload := trimmed
	if payload[0] != '{' {
		decoded, ok := decodeBase64JSON(string(trimmed))
		if !ok {
			return nil, fmt.Errorf("%w: expected JSON or Base64-encoded JSON", ErrInvalidCredentials)
		}
		payload = decoded
	}

	var creds Credentials
	if err := json.Unmarshal(payload, &creds); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	return NormalizeCredentials(&creds)
}

// ParseCredentialsString parses service account credentials from raw JSON or
// Base64/Base64URL-encoded JSON.
func ParseCredentialsString(raw string) (*Credentials, error) {
	return ParseCredentials([]byte(raw))
}

// LoadCredentialsFile reads and validates service account credentials from a
// JSON (or Base64-encoded JSON) file.
func LoadCredentialsFile(path string) (*Credentials, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s: %v", ErrInvalidCredentials, path, err)
	}
	return ParseCredentials(raw)
}

// CredentialsFromParts builds validated credentials without a JSON file.
// privateKey accepts PKCS#8 PEM, single-line PEM with literal `\n`, Base64 PEM,
// or Base64 PKCS#8 DER. tokenURI defaults to DefaultTokenURI when empty.
func CredentialsFromParts(serviceAccountID, keyID, privateKey, tokenURI string) (*Credentials, error) {
	return NormalizeCredentials(&Credentials{
		ServiceAccountID: serviceAccountID,
		KeyID:            keyID,
		PrivateKey:       privateKey,
		TokenURI:         tokenURI,
	})
}

// LoadCredentialsFromEnv resolves service account credentials from the process
// environment in the following order:
//  1. LEAFLOW_CREDENTIALS (inline JSON, Base64/Base64URL JSON, or file path)
//  2. LEAFLOW_CREDENTIALS_BASE64 (Base64/Base64URL JSON)
//  3. LEAFLOW_SERVICE_ACCOUNT_ID + LEAFLOW_SERVICE_ACCOUNT_KEY_ID + LEAFLOW_SERVICE_ACCOUNT_PRIVATE_KEY
//
// LEAFLOW_TOKEN_URI overrides token_uri when set.
func LoadCredentialsFromEnv() (*Credentials, error) {
	var (
		creds *Credentials
		err   error
	)

	switch {
	case strings.TrimSpace(os.Getenv(EnvCredentials)) != "":
		val := strings.TrimSpace(os.Getenv(EnvCredentials))
		if strings.HasPrefix(val, "{") {
			creds, err = ParseCredentials([]byte(val))
		} else if decoded, ok := decodeBase64JSON(val); ok {
			creds, err = ParseCredentials(decoded)
		} else {
			creds, err = LoadCredentialsFile(val)
		}
	case strings.TrimSpace(os.Getenv(EnvCredentialsBase64)) != "":
		val := strings.TrimSpace(os.Getenv(EnvCredentialsBase64))
		decoded, ok := decodeBase64JSON(val)
		if !ok {
			return nil, fmt.Errorf("%w: %s is not valid Base64-encoded JSON", ErrInvalidCredentials, EnvCredentialsBase64)
		}
		creds, err = ParseCredentials(decoded)
	case strings.TrimSpace(os.Getenv(EnvServiceAccountID)) != "" ||
		strings.TrimSpace(os.Getenv(EnvServiceAccountKeyID)) != "" ||
		strings.TrimSpace(os.Getenv(EnvServiceAccountPrivateKey)) != "":
		creds, err = CredentialsFromParts(
			os.Getenv(EnvServiceAccountID),
			os.Getenv(EnvServiceAccountKeyID),
			os.Getenv(EnvServiceAccountPrivateKey),
			os.Getenv(EnvTokenURI),
		)
	default:
		return nil, ErrNoCredentials
	}

	if err != nil {
		return nil, err
	}

	if override := strings.TrimSpace(os.Getenv(EnvTokenURI)); override != "" {
		if err := validateTokenURI(override); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidCredentials, EnvTokenURI, err)
		}
		creds.TokenURI = override
	}

	return creds, nil
}

// NormalizeCredentials validates required fields and canonicalizes PrivateKey
// to standard PKCS#8 PEM.
func NormalizeCredentials(in *Credentials) (*Credentials, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: nil credentials", ErrInvalidCredentials)
	}

	out := *in
	out.Type = strings.TrimSpace(out.Type)
	out.ProjectID = strings.TrimSpace(out.ProjectID)
	out.ServiceAccountID = strings.TrimSpace(out.ServiceAccountID)
	out.Name = strings.TrimSpace(out.Name)
	out.KeyID = strings.TrimSpace(out.KeyID)
	out.Algorithm = strings.TrimSpace(out.Algorithm)
	out.TokenURI = strings.TrimSpace(out.TokenURI)

	if out.Type != "" && out.Type != "service_account" {
		return nil, fmt.Errorf("%w: unsupported credential type %q", ErrInvalidCredentials, out.Type)
	}
	if out.Type == "" {
		out.Type = "service_account"
	}

	if out.Algorithm != "" && out.Algorithm != "EdDSA" {
		return nil, fmt.Errorf("%w: unsupported algorithm %q", ErrInvalidCredentials, out.Algorithm)
	}
	if out.Algorithm == "" {
		out.Algorithm = "EdDSA"
	}

	if out.ServiceAccountID == "" {
		return nil, fmt.Errorf("%w: missing service_account_id", ErrInvalidCredentials)
	}
	if out.KeyID == "" {
		return nil, fmt.Errorf("%w: missing key_id", ErrInvalidCredentials)
	}

	_, canonicalPEM, err := parseEd25519PrivateKey(out.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}
	out.PrivateKey = canonicalPEM

	if out.TokenURI == "" {
		out.TokenURI = DefaultTokenURI
	} else if err := validateTokenURI(out.TokenURI); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	return &out, nil
}

// SignAssertion creates a compact RFC 7523 EdDSA JWS signed by creds for tokenURI.
func SignAssertion(creds *Credentials, tokenURI string, now time.Time) (string, error) {
	normalized, err := NormalizeCredentials(creds)
	if err != nil {
		return "", err
	}

	uri := strings.TrimSpace(tokenURI)
	if uri == "" {
		uri = normalized.TokenURI
	}
	if err := validateTokenURI(uri); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	priv, _, err := parseEd25519PrivateKey(normalized.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	return signAssertionWithKey(normalized.ServiceAccountID, normalized.KeyID, priv, uri, now, defaultAssertionLifetime)
}

func signAssertionWithKey(
	serviceAccountID string,
	keyID string,
	priv ed25519.PrivateKey,
	tokenURI string,
	now time.Time,
	lifetime time.Duration,
) (string, error) {
	if lifetime <= 0 || lifetime > maxAssertionLifetime {
		lifetime = defaultAssertionLifetime
	}

	headerJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}{
		Alg: "EdDSA",
		Typ: "JWT",
		Kid: keyID,
	})
	if err != nil {
		return "", err
	}

	issuedAt := now.UTC()
	claimsJSON, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud string `json:"aud"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{
		Iss: serviceAccountID,
		Sub: serviceAccountID,
		Aud: tokenURI,
		Iat: issuedAt.Unix(),
		Exp: issuedAt.Add(lifetime).Unix(),
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	sig := ed25519.Sign(priv, []byte(signingInput))

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func parseEd25519PrivateKey(raw string) (ed25519.PrivateKey, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errors.New("missing private_key")
	}

	if strings.Contains(trimmed, `\n`) && !strings.Contains(trimmed, "\n") {
		trimmed = strings.ReplaceAll(trimmed, `\r\n`, "\n")
		trimmed = strings.ReplaceAll(trimmed, `\n`, "\n")
	}

	var der []byte
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		der = block.Bytes
	} else if decoded, ok := decodeBase64Any(trimmed); ok {
		if block, _ := pem.Decode(decoded); block != nil {
			der = block.Bytes
		} else {
			der = decoded
		}
	} else {
		return nil, "", errors.New("private_key must be PKCS#8 PEM or Base64-encoded PEM/DER")
	}

	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, "", fmt.Errorf("invalid PKCS#8 private_key: %v", err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, "", fmt.Errorf("private_key must be Ed25519, got %T", parsed)
	}

	canonicalDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, "", err
	}
	canonicalPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: canonicalDER,
	}))

	return priv, canonicalPEM, nil
}

func decodeBase64JSON(raw string) ([]byte, bool) {
	decoded, ok := decodeBase64Any(raw)
	if !ok {
		return nil, false
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	return trimmed, true
}

func decodeBase64Any(raw string) ([]byte, bool) {
	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, raw)
	if compact == "" {
		return nil, false
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if out, err := enc.DecodeString(compact); err == nil && len(out) > 0 {
			return out, true
		}
	}
	return nil, false
}

func validateTokenURI(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid token_uri %q", raw)
	}
	return nil
}
