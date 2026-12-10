package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

var ErrNoProtectedData = errors.New("oauth: no protected data")

// BytesStore persists small secret blobs, such as resumable-upload checkpoints.
// Load returns ErrNoProtectedData when absent and gives ownership of the
// decrypted bytes to the caller. Save replaces the old value atomically.
type BytesStore interface {
	Load(context.Context) ([]byte, error)
	Save(context.Context, []byte) error
	Delete(context.Context) error
}

type protectedTokenStore struct {
	bytes BytesStore
}

// NewDPAPIStore stores OAuth credentials using the current Windows user's
// DPAPI protection. Use a separate, stable app-data file path per account.
// It fails closed outside Windows and never writes a plaintext fallback.
func NewDPAPIStore(path string) (Store, error) {
	b, err := NewDPAPIBytesStore(path)
	if err != nil {
		return nil, err
	}
	return NewProtectedStore(b)
}

// NewProtectedStore adapts an authenticated encrypted blob backend to OAuth.
// The caller is responsible for supplying protected storage, never plaintext.
func NewProtectedStore(b BytesStore) (Store, error) {
	if b == nil {
		return nil, errors.New("oauth: protected storage required")
	}
	return &protectedTokenStore{bytes: b}, nil
}

func (s *protectedTokenStore) Load(ctx context.Context) (Token, error) {
	plain, err := s.bytes.Load(ctx)
	if errors.Is(err, ErrNoProtectedData) {
		return Token{}, ErrNoToken
	}
	if err != nil {
		return Token{}, err
	}
	defer clear(plain)
	var token Token
	if json.Unmarshal(plain, &token) != nil || !validStoredToken(token) {
		return Token{}, errors.New("oauth: invalid protected token")
	}
	return token, nil
}

func (s *protectedTokenStore) Save(ctx context.Context, t Token) error {
	if !validStoredToken(t) {
		return errors.New("oauth: invalid token")
	}
	plain, err := json.Marshal(t)
	if err != nil {
		return errors.New("oauth: encoding token failed")
	}
	defer clear(plain)
	return s.bytes.Save(ctx, plain)
}

func (s *protectedTokenStore) Delete(ctx context.Context) error {
	return s.bytes.Delete(ctx)
}

func validStoredToken(t Token) bool {
	return validTokenValue(t.AccessToken) && validTokenValue(t.RefreshToken) && strings.EqualFold(t.TokenType, "Bearer") && !t.Expiry.IsZero()
}
