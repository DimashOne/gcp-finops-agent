package agent

import (
	"fmt"
	"testing"
	"time"
)

func TestIdleChatsAreForgotten(t *testing.T) {
	var c chats
	now := time.Now()
	busy := chatKey{"u", "busy"}
	c.begin(busy, now.Add(-2*chatTTL)) // still running, so it must stay
	old := chatKey{"u", "old"}
	c.begin(old, now.Add(-2*chatTTL))
	c.use[old].running = 0
	if idle := c.begin(chatKey{"u", "new"}, now); len(idle) != 1 || idle[0] != old {
		t.Fatalf("got %v", idle)
	}
	c.end(chatKey{"u", "new"})
	for i := range maxChats {
		k := chatKey{"u", fmt.Sprint(i)}
		c.begin(k, now)
		c.end(k)
	}
	if len(c.use) > maxChats || c.use[busy] == nil {
		t.Errorf("%d chats kept, busy kept: %v", len(c.use), c.use[busy] != nil)
	}
}

func TestLongChatsStartAgain(t *testing.T) {
	var c chats
	key := chatKey{"u", "s"}
	for i := range maxTurns {
		if got := c.begin(key, time.Now()); len(got) != 0 {
			t.Fatalf("turn %d: forgot %v", i, got)
		}
		c.end(key)
	}
	if got := c.begin(key, time.Now()); len(got) != 1 || got[0] != key {
		t.Fatalf("got %v", got)
	}
	c.end(key)
	if got := c.begin(key, time.Now()); len(got) != 0 {
		t.Errorf("the count must start again, forgot %v", got)
	}
}
