package netguard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"cloud.google.com/go/auth/credentials/idtoken"
)

const (
	iapHeader = "X-Goog-Iap-Jwt-Assertion"
	iapIssuer = "https://cloud.google.com/iap"
	clockSkew = 30 * time.Second
)

// iapAudience is the audience of IAP on a Cloud Run service, or on a load balancer backend.
var iapAudience = regexp.MustCompile(`^/projects/\d+/(locations/[a-z0-9-]+/services/[a-z0-9-]+|global/backendServices/\d+)$`)

// User is the person or service account that IAP let in.
type User struct {
	ID    string // stable identifier
	Email string
}

type userKey struct{}

// WithUser stores the checked user in the request context.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// UserFrom returns the user checked by RequireIAP. Without IAP there is none.
func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

// CheckIAPAudience rejects a value that can never match an IAP token.
func CheckIAPAudience(audience string) error {
	if !iapAudience.MatchString(audience) {
		return fmt.Errorf("IAP audience %q must look like /projects/PROJECT_NUMBER/locations/REGION/services/SERVICE", audience)
	}
	return nil
}

type validateFunc func(ctx context.Context, token, audience string) (*idtoken.Payload, error)

// RequireIAP lets a request through only with a valid assertion signed by Identity-Aware Proxy.
// /healthz stays open, because health checks do not pass through IAP.
func RequireIAP(audience string, next http.Handler) http.Handler {
	return requireIAP(audience, safely(idtoken.Validate), time.Now, next)
}

// safely turns a panic into an error: the library indexes into malformed tokens without checks.
func safely(f validateFunc) validateFunc {
	return func(ctx context.Context, token, audience string) (p *idtoken.Payload, err error) {
		defer func() {
			if recover() != nil {
				p, err = nil, errors.New("malformed token")
			}
		}()
		if p, err = f(ctx, token, audience); err == nil && p == nil {
			err = errors.New("empty token")
		}
		return p, err
	}
}

func requireIAP(audience string, validate validateFunc, now func() time.Time, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		user, err := iapUser(r, audience, validate, now())
		if err != nil {
			http.Error(w, "a valid Identity-Aware Proxy sign-in is required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
	})
}

func iapUser(r *http.Request, audience string, validate validateFunc, now time.Time) (User, error) {
	token := r.Header.Get(iapHeader)
	if token == "" {
		return User{}, errors.New("no assertion")
	}
	p, err := validate(r.Context(), token, audience)
	if err != nil {
		return User{}, err
	}
	// The library also accepts ordinary Google ID tokens, and any service account can mint one for
	// any audience. Only the issuer tells them apart from IAP.
	if p.Issuer != iapIssuer {
		return User{}, errors.New("wrong issuer")
	}
	if time.Unix(p.IssuedAt, 0).After(now.Add(clockSkew)) {
		return User{}, errors.New("issued in the future")
	}
	if p.Subject == "" {
		return User{}, errors.New("no subject")
	}
	email, _ := p.Claims["email"].(string)
	return User{ID: p.Subject, Email: email}, nil
}
