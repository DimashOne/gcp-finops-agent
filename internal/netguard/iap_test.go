package netguard

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth/credentials/idtoken"
)

const audience = "/projects/123/locations/europe-west2/services/finops"

// TestRequireIAP signs real ES256 tokens and serves the public key from a local server.
func TestRequireIAP(t *testing.T) {
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	key, otherKey := newKey(), newKey()
	b64 := base64.RawURLEncoding.EncodeToString
	pad := func(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }
	certs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
			"kid": "k1", "alg": "ES256", "kty": "EC", "crv": "P-256", "x": b64(pad(key.X)), "y": b64(pad(key.Y))}}})
	}))
	defer certs.Close()
	validator, err := idtoken.NewValidator(&idtoken.ValidatorOptions{Client: certs.Client(), ES256CertsURL: certs.URL})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	sign := func(k *ecdsa.PrivateKey, change map[string]any) string {
		claims := map[string]any{"iss": iapIssuer, "aud": audience, "sub": "accounts.google.com:1", "email": "a@example.com",
			"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()}
		for c, v := range change {
			claims[c] = v
		}
		raw, _ := json.Marshal(claims)
		body := b64([]byte(`{"alg":"ES256","kid":"k1","typ":"JWT"}`)) + "." + b64(raw)
		sum := sha256.Sum256([]byte(body))
		r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return body + "." + b64(append(pad(r), pad(s)...))
	}

	var got User
	h := requireIAP(audience, safely(validator.Validate), func() time.Time { return now }, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = UserFrom(r.Context())
	}))
	call := func(path, token string) int {
		got = User{}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set(iapHeader, token)
		}
		// Without IAP in front, anyone can set this header, so it must never be trusted.
		req.Header.Set("X-Goog-Authenticated-User-Email", "accounts.google.com:boss@example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := call("/", sign(key, nil)); code != 200 || got != (User{ID: "accounts.google.com:1", Email: "a@example.com"}) {
		t.Fatalf("valid token: %d, %+v", code, got)
	}
	if code := call("/healthz", ""); code != 200 || got != (User{}) {
		t.Fatalf("health check: %d, %+v", code, got)
	}
	for name, token := range map[string]string{
		"missing":        "",
		"garbage":        "a.b.c",
		"null header":    b64([]byte("null")) + "." + b64([]byte("{}")) + ".AA",
		"null payload":   b64([]byte(`{"alg":"ES256","kid":"k1"}`)) + "." + b64([]byte("null")) + ".AA",
		"short":          strings.Join(strings.Split(sign(key, nil), ".")[:2], ".") + ".AAAA",
		"other key":      sign(otherKey, nil),
		"other audience": sign(key, map[string]any{"aud": "/projects/123/locations/europe-west2/services/other"}),
		"other issuer":   sign(key, map[string]any{"iss": "https://accounts.google.com"}),
		"expired":        sign(key, map[string]any{"exp": now.Add(-time.Minute).Unix()}),
		"future":         sign(key, map[string]any{"iat": now.Add(time.Hour).Unix()}),
		"no subject":     sign(key, map[string]any{"sub": ""}),
	} {
		for _, path := range []string{"/", "/mcp", "/api/chat"} {
			if code := call(path, token); code != http.StatusUnauthorized {
				t.Errorf("%s on %s: got %d, want 401", name, path, code)
			}
		}
	}
	if _, ok := UserFrom(context.Background()); ok {
		t.Error("no user without IAP")
	}
}

func TestCheckIAPAudience(t *testing.T) {
	for _, ok := range []string{audience, "/projects/1/global/backendServices/2"} {
		if err := CheckIAPAudience(ok); err != nil {
			t.Error(err)
		}
	}
	for _, bad := range []string{"", "/projects/my-project/locations/europe-west2/services/finops", "https://finops.run.app", audience + "/"} {
		if CheckIAPAudience(bad) == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
