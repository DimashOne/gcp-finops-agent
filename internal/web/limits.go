package web

import (
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"gcp-finops-agent/internal/netguard"
)

// Limits for one signed-in user. They keep one person or script from using up the model budget and
// the single instance. The local server has no users and no limits.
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

func (q *quota) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := netguard.UserFrom(r.Context())
		if !ok {
			next(w, r)
			return
		}
		if !q.start(user.ID) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests; wait a minute and try again"})
			return
		}
		defer q.finish(user.ID)
		next(w, r)
	}
}

func (q *quota) start(user string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.users[user]
	if u == nil {
		u = &userQuota{rate: rate.NewLimiter(q.every, q.burst)}
		q.users[user] = u
	}
	if u.running >= q.atOnce || !u.rate.Allow() {
		return false
	}
	u.running++
	return true
}

func (q *quota) finish(user string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.users[user].running--
}
