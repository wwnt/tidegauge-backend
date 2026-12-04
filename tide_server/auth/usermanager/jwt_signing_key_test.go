package usermanager

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestResolveSigningKeyConfigured(t *testing.T) {
	const configured = "  0123456789abcdef0123456789abcdef  "
	key1, ephemeral1, err := ResolveSigningKey(configured)
	if err != nil {
		t.Fatalf("ResolveSigningKey error: %v", err)
	}
	if ephemeral1 {
		t.Fatalf("expected ephemeral=false for configured secret")
	}
	if string(key1) != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected key: %q", string(key1))
	}

	key2, ephemeral2, err := ResolveSigningKey(configured)
	if err != nil {
		t.Fatalf("second ResolveSigningKey error: %v", err)
	}
	if ephemeral2 || !bytes.Equal(key1, key2) {
		t.Fatalf("expected deterministic non-ephemeral key across restarts")
	}
}

func TestResolveSigningKeyEphemeralFallback(t *testing.T) {
	key1, ephemeral1, err := ResolveSigningKey("")
	if err != nil {
		t.Fatalf("ResolveSigningKey empty error: %v", err)
	}
	if !ephemeral1 {
		t.Fatalf("expected ephemeral=true for empty secret")
	}
	if len(key1) != MinRecommendedSigningKeyBytes {
		t.Fatalf("len(key1) = %d, want %d", len(key1), MinRecommendedSigningKeyBytes)
	}

	key2, ephemeral2, err := ResolveSigningKey("   ")
	if err != nil {
		t.Fatalf("ResolveSigningKey whitespace error: %v", err)
	}
	if !ephemeral2 {
		t.Fatalf("expected ephemeral=true for whitespace secret")
	}
	if bytes.Equal(key1, key2) {
		t.Fatalf("expected distinct ephemeral keys on consecutive calls")
	}
}

func TestJwtTokenSurvivesRestartWithPersistentSecret(t *testing.T) {
	key, ephemeral, err := ResolveSigningKey("persistent-secret-key-at-least-32-bytes!!")
	if err != nil || ephemeral {
		t.Fatalf("ResolveSigningKey failed: ephemeral=%v err=%v", ephemeral, err)
	}

	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "alice",
		Issuer:    "navi-tech.net",
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	})
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}

	// Simulate a new server process initialized with the same jwt.secret.
	restarted := NewJwt(nil, key, "navi-tech.net", time.Hour)
	req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	gotUser, err := restarted.GetLoginUser(req)
	if err != nil {
		t.Fatalf("GetLoginUser error: %v", err)
	}
	if gotUser != "alice" {
		t.Fatalf("GetLoginUser = %q, want %q", gotUser, "alice")
	}

	// A process started with a different ephemeral key must reject the old token.
	otherKey, _, err := ResolveSigningKey("")
	if err != nil {
		t.Fatalf("ephemeral key: %v", err)
	}
	otherServer := NewJwt(nil, otherKey, "navi-tech.net", time.Hour)
	gotOther, err := otherServer.GetLoginUser(req)
	if err != nil {
		t.Fatalf("GetLoginUser with other key error: %v", err)
	}
	if gotOther != "" {
		t.Fatalf("expected empty username for token signed with a different key, got %q", gotOther)
	}
}
