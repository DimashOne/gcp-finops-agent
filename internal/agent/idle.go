package agent

import (
	"context"
	"sync"
	"time"

	"google.golang.org/adk/v2/session"
)

const (
	maxChats = 200
	maxTurns = 100 // then the chat starts again without its history
	chatTTL  = 24 * time.Hour
)

type chatKey struct{ user, session string }

type chatUse struct {
	last    time.Time
	running int
	turns   int
}

// chats remembers when each chat was used, because the in-memory session service keeps every chat forever.
type chats struct {
	mu  sync.Mutex
	use map[chatKey]*chatUse
}

// begin marks a chat as running and returns the chats whose history must go.
func (c *chats) begin(key chatKey, now time.Time) (idle []chatKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.use == nil {
		c.use = map[chatKey]*chatUse{}
	}
	if c.use[key] == nil {
		c.use[key] = &chatUse{}
	}
	if u := c.use[key]; u.turns >= maxTurns && u.running == 0 {
		idle = append(idle, key)
		u.turns = 0
	}
	c.use[key].turns++
	c.use[key].last = now
	c.use[key].running++
	for k, u := range c.use {
		if u.running == 0 && now.Sub(u.last) > chatTTL {
			idle = append(idle, k)
			delete(c.use, k)
		}
	}
	for len(c.use) > maxChats {
		var oldest *chatKey
		for k, u := range c.use {
			if u.running == 0 && (oldest == nil || u.last.Before(c.use[*oldest].last)) {
				oldest = &k
			}
		}
		if oldest == nil {
			break
		}
		idle = append(idle, *oldest)
		delete(c.use, *oldest)
	}
	return idle
}

func (c *chats) end(key chatKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.use[key].running--
	c.use[key].last = time.Now()
}

func (rt *Runtime) forget(ctx context.Context, idle []chatKey) {
	for _, k := range idle {
		_ = rt.Sessions.Delete(ctx, &session.DeleteRequest{AppName: AppName, UserID: k.user, SessionID: k.session})
	}
}
