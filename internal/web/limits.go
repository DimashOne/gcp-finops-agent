package web

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"gcp-finops-agent/internal/netguard"
)

// Limits for one signed-in user, or for one address on an open server. They keep one person or script
// from using up the model budget and the single instance. Requests from this machine have no limits.
const (
	chatPerHour    = 60
	chatBurst      = 10
	chatAtOnce     = 2
	uploadsPerHour = 60
	uploadsBurst   = 10
	mcpPerHour     = 600
	mcpBurst       = 60
	mcpAtOnce      = 4

	maxChatBody = 32 << 10
	maxChatID   = 64
	uploadTime  = 2 * time.Minute
	maxCallers  = 10_000 // remembered by one quota
)

type quota struct {
	mu     sync.Mutex
	users  map[string]*userQuota
	every  rate.Limit
	burst  int
	atOnce int // running requests
}

type userQuota struct {
	rate    *rate.Limiter
	running int
}

func newQuota(perHour, burst, atOnce int) *quota {
	return &quota{users: map[string]*userQuota{}, every: rate.Every(time.Hour / time.Duration(perHour)), burst: burst, atOnce: atOnce}
}

// caller is the signed-in user, or the address of a remote client without one. It is empty for this machine.
func caller(r *http.Request) string {
	if user, ok := netguard.UserFrom(r.Context()); ok {
		return user.ID
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && net.ParseIP(host).IsLoopback() {
		return ""
	}
	return "address " + host
}

func (q *quota) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := caller(r)
		if user == "" {
			next(w, r)
			return
		}
		if reason := q.start(user); reason != "" {
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusTooManyRequests, reason)
			return
		}
		defer q.finish(user)
		next(w, r)
	}
}

// start returns why the request must wait, or nothing when it may run.
func (q *quota) start(user string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.users[user]
	if u == nil {
		if len(q.users) >= maxCallers {
			for name, old := range q.users {
				if old.running == 0 && old.rate.Tokens() >= float64(q.burst) {
					delete(q.users, name)
				}
			}
		}
		u = &userQuota{rate: rate.NewLimiter(q.every, q.burst)}
		q.users[user] = u
	}
	if u.running >= q.atOnce {
		return fmt.Sprintf("you already have %d running at once, which is the limit; wait until one finishes", q.atOnce)
	}
	if !u.rate.Allow() {
		return "too many requests; wait a minute and try again"
	}
	u.running++
	return ""
}

func (q *quota) finish(user string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.users[user].running--
}
