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

type chatKey struct{ owner, chat string }

type chatUse struct {
	last    time.Time
	running bool
	turns   int
}

// chats remembers when each chat was used, because the in-memory session service keeps every chat forever.
type chats struct {
	mu  sync.Mutex
	use map[chatKey]*chatUse
}

// begin marks a chat as running and returns the chats whose history must go. It refuses a chat that
// already runs, because two answers would mix in one history.
func (c *chats) begin(key chatKey, now time.Time) (idle []chatKey, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.use == nil {
		c.use = map[chatKey]*chatUse{}
	}
	u := c.use[key]
	if u == nil {
		u = &chatUse{}
		c.use[key] = u
	}
	if u.running {
		return nil, false
	}
	if u.turns >= maxTurns {
		idle = append(idle, key)
		u.turns = 0
	}
	u.turns++
	u.last = now
	u.running = true
	for k, u := range c.use {
		if !u.running && now.Sub(u.last) > chatTTL {
			idle = append(idle, k)
			delete(c.use, k)
		}
	}
	for len(c.use) > maxChats {
		var oldest *chatKey
		for k, u := range c.use {
			if !u.running && (oldest == nil || u.last.Before(c.use[*oldest].last)) {
				oldest = &k
			}
		}
		if oldest == nil {
			break
		}
		idle = append(idle, *oldest)
		delete(c.use, *oldest)
	}
	return idle, true
}

func (c *chats) end(key chatKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.use[key].running = false
	c.use[key].last = time.Now()
}

func (rt *Runtime) forget(ctx context.Context, idle []chatKey) {
	for _, k := range idle {
		_ = rt.Sessions.Delete(ctx, &session.DeleteRequest{AppName: AppName, UserID: k.owner, SessionID: k.chat})
	}
}
