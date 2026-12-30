package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestShutdownWaitsForRunningRequests(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	ctx, stop := context.WithCancel(t.Context())
	started, stopped := make(chan bool), make(chan error, 1)
	go func() {
		stopped <- listenAndServe(ctx, addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			time.Sleep(300 * time.Millisecond)
			_, _ = io.WriteString(w, "done")
		}))
	}()
	body := make(chan string, 1)
	go func() {
		for range 100 {
			if res, err := http.Get("http://" + addr); err == nil {
				raw, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				body <- string(raw)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		body <- "no connection"
	}()
	<-started
	stop()
	if err := <-stopped; err != nil {
		t.Error(err)
	}
	select {
	case got := <-body:
		if got != "done" {
			t.Errorf("got %q", got)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("the server stopped before the answer was sent")
	}
}
