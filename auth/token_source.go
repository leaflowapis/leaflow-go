package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultRefreshMargin = 60 * time.Second

// Token is an exchanged project-scoped Bearer token returned by IAM.
type Token struct {
	AccessToken string
	TokenType   string
	ExpiresAt   time.Time
	ExpiresIn   int64
}

// Option customizes a TokenSource.
type Option func(*tokenSourceConfig)

type tokenSourceConfig struct {
	httpClient        *http.Client
	tokenURI          string
	refreshMargin     time.Duration
	assertionLifetime time.Duration
	now               func() time.Time
}

// WithHTTPClient sets the HTTP client used for RFC 7523 token exchanges.
func WithHTTPClient(client *http.Client) Option {
	return func(cfg *tokenSourceConfig) {
		if client != nil {
			cfg.httpClient = client
		}
	}
}

// WithTokenURI overrides the token_uri from Credentials.
func WithTokenURI(uri string) Option {
	return func(cfg *tokenSourceConfig) {
		cfg.tokenURI = strings.TrimSpace(uri)
	}
}

// WithRefreshMargin sets how early before expiry a cached token is refreshed.
// Defaults to 60 seconds.
func WithRefreshMargin(margin time.Duration) Option {
	return func(cfg *tokenSourceConfig) {
		if margin >= 0 {
			cfg.refreshMargin = margin
		}
	}
}

// WithAssertionLifetime sets the signed JWT assertion lifetime (must be <= 5m).
// Defaults to 60 seconds.
func WithAssertionLifetime(lifetime time.Duration) Option {
	return func(cfg *tokenSourceConfig) {
		if lifetime > 0 && lifetime <= maxAssertionLifetime {
			cfg.assertionLifetime = lifetime
		}
	}
}

type exchangeCall struct {
	done  chan struct{}
	token Token
	err   error
}

// TokenSource mints, caches, and automatically refreshes scoped Bearer tokens
// for a Leaflow service account. It is safe for concurrent use.
type TokenSource struct {
	creds             Credentials
	priv              ed25519.PrivateKey
	tokenURI          string
	httpClient        *http.Client
	refreshMargin     time.Duration
	assertionLifetime time.Duration
	now               func() time.Time

	mu       sync.Mutex
	cached   Token
	inFlight *exchangeCall
}

// NewTokenSource validates creds and returns a caching TokenSource.
func NewTokenSource(creds *Credentials, opts ...Option) (*TokenSource, error) {
	normalized, err := NormalizeCredentials(creds)
	if err != nil {
		return nil, err
	}

	cfg := tokenSourceConfig{
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		refreshMargin:     defaultRefreshMargin,
		assertionLifetime: defaultAssertionLifetime,
		now:               time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	tokenURI := normalized.TokenURI
	if cfg.tokenURI != "" {
		if err := validateTokenURI(cfg.tokenURI); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
		}
		tokenURI = cfg.tokenURI
	}

	priv, _, err := parseEd25519PrivateKey(normalized.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	return &TokenSource{
		creds:             *normalized,
		priv:              priv,
		tokenURI:          tokenURI,
		httpClient:        cfg.httpClient,
		refreshMargin:     cfg.refreshMargin,
		assertionLifetime: cfg.assertionLifetime,
		now:               cfg.now,
	}, nil
}

// NewTokenSourceFromEnv loads credentials via LoadCredentialsFromEnv and builds a TokenSource.
func NewTokenSourceFromEnv(opts ...Option) (*TokenSource, error) {
	creds, err := LoadCredentialsFromEnv()
	if err != nil {
		return nil, err
	}
	return NewTokenSource(creds, opts...)
}

// NewTokenSourceFromFile loads credentials from path and builds a TokenSource.
func NewTokenSourceFromFile(path string, opts ...Option) (*TokenSource, error) {
	creds, err := LoadCredentialsFile(path)
	if err != nil {
		return nil, err
	}
	return NewTokenSource(creds, opts...)
}

// Token returns a valid scoped Bearer token string, exchanging or refreshing as needed.
func (s *TokenSource) Token(ctx context.Context) (string, error) {
	tok, err := s.TokenDetail(ctx)
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// TokenDetail returns the cached or freshly exchanged Token with expiry metadata.
func (s *TokenSource) TokenDetail(ctx context.Context) (Token, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.isUsableLocked(s.cached) {
		tok := s.cached
		s.mu.Unlock()
		return tok, nil
	}

	if call := s.inFlight; call != nil {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return Token{}, ctx.Err()
		}
	}

	call := &exchangeCall{
		done: make(chan struct{}),
	}
	s.inFlight = call
	s.mu.Unlock()

	tok, err := s.exchange(ctx)

	s.mu.Lock()
	if err == nil {
		s.cached = tok
	}
	s.inFlight = nil
	s.mu.Unlock()

	call.token = tok
	call.err = err
	close(call.done)

	return tok, err
}

// Invalidate drops the cached token so the next call forces a fresh exchange.
func (s *TokenSource) Invalidate() {
	s.mu.Lock()
	s.cached = Token{}
	s.mu.Unlock()
}

// ServiceAccountID returns the authenticated service account identifier.
func (s *TokenSource) ServiceAccountID() string {
	return s.creds.ServiceAccountID
}

// ProjectID returns the owning project ID recorded in the credentials, if present.
func (s *TokenSource) ProjectID() string {
	return s.creds.ProjectID
}

// KeyID returns the signing key identifier used in JWT assertions.
func (s *TokenSource) KeyID() string {
	return s.creds.KeyID
}

// TokenURI returns the RFC 7523 token endpoint URL used for exchanges.
func (s *TokenSource) TokenURI() string {
	return s.tokenURI
}

func (s *TokenSource) isUsableLocked(tok Token) bool {
	if tok.AccessToken == "" {
		return false
	}
	if tok.ExpiresAt.IsZero() {
		return true
	}
	return s.now().Add(s.refreshMargin).Before(tok.ExpiresAt)
}

func (s *TokenSource) exchange(ctx context.Context) (Token, error) {
	assertion, err := signAssertionWithKey(
		s.creds.ServiceAccountID,
		s.creds.KeyID,
		s.priv,
		s.tokenURI,
		s.now(),
		s.assertionLifetime,
	)
	if err != nil {
		return Token{}, err
	}

	payload, err := json.Marshal(struct {
		GrantType string `json:"grant_type"`
		Assertion string `json:"assertion"`
	}{
		GrantType: GrantTypeJWTBearer,
		Assertion: assertion,
	})
	if err != nil {
		return Token{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURI, bytes.NewReader(payload))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return Token{}, ErrRejected
		case http.StatusTooManyRequests:
			return Token{}, ErrRateLimited
		default:
			return Token{}, fmt.Errorf("%w (%d): %s", ErrExchangeFailed, resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}

	var decoded struct {
		AccessToken string    `json:"access_token"`
		TokenType   string    `json:"token_type"`
		ExpiresIn   int64     `json:"expires_in"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return Token{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}
	if decoded.AccessToken == "" {
		return Token{}, fmt.Errorf("%w: empty access_token in response", ErrExchangeFailed)
	}

	expiresAt := decoded.ExpiresAt
	if expiresAt.IsZero() && decoded.ExpiresIn > 0 {
		expiresAt = s.now().Add(time.Duration(decoded.ExpiresIn) * time.Second)
	}
	tokenType := decoded.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}

	return Token{
		AccessToken: decoded.AccessToken,
		TokenType:   tokenType,
		ExpiresAt:   expiresAt,
		ExpiresIn:   decoded.ExpiresIn,
	}, nil
}
