package auth

import (
	"errors"
	"io"
	"net/http"
)

// Transport is an http.RoundTripper that attaches a fresh service account
// Bearer token to every outgoing request and retries once on 401 after
// invalidating the cached token.
type Transport struct {
	Source *TokenSource
	Base   http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.Source == nil {
		return nil, errors.New("leaflow auth: Transport.Source is nil")
	}

	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}

	token, err := t.Source.Token(req.Context())
	if err != nil {
		return nil, err
	}

	first := req.Clone(req.Context())
	first.Header.Set("Authorization", "Bearer "+token)

	resp, err := base.RoundTrip(first)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}

	// Only retry when the body is empty or replayable via GetBody.
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		return resp, nil
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	t.Source.Invalidate()
	fresh, err := t.Source.Token(req.Context())
	if err != nil {
		return nil, err
	}

	retry := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody && req.GetBody != nil {
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, bodyErr
		}
		retry.Body = body
	}
	retry.Header.Set("Authorization", "Bearer "+fresh)

	return base.RoundTrip(retry)
}

// HTTPClient returns an *http.Client backed by Transport. It can be passed
// directly to any generated Leaflow ogen client via WithClient(...), or used
// for raw HTTP calls.
func (s *TokenSource) HTTPClient(base ...http.RoundTripper) *http.Client {
	var rt http.RoundTripper
	if len(base) > 0 {
		rt = base[0]
	}
	return &http.Client{
		Transport: &Transport{
			Source: s,
			Base:   rt,
		},
	}
}
