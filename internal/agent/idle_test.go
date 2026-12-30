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
	c.use[old].running = false
	if idle, _ := c.begin(chatKey{"u", "new"}, now); len(idle) != 1 || idle[0] != old {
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
		if got, _ := c.begin(key, time.Now()); len(got) != 0 {
			t.Fatalf("turn %d: forgot %v", i, got)
		}
		c.end(key)
	}
	if got, _ := c.begin(key, time.Now()); len(got) != 1 || got[0] != key {
		t.Fatalf("got %v", got)
	}
	c.end(key)
	if got, _ := c.begin(key, time.Now()); len(got) != 0 {
		t.Errorf("the count must start again, forgot %v", got)
	}
}

func TestOneAnswerAtATimeInAChat(t *testing.T) {
	var c chats
	first, second := chatKey{"u", "tab-1"}, chatKey{"u", "tab-2"}
	for _, key := range []chatKey{first, second} {
		if _, ok := c.begin(key, time.Now()); !ok {
			t.Fatalf("%v must start", key)
		}
	}
	if _, ok := c.begin(first, time.Now()); ok {
		t.Error("a second answer started in a busy chat")
	}
	c.end(first)
	if _, ok := c.begin(first, time.Now()); !ok {
		t.Error("the chat must be free again")
	}
}
