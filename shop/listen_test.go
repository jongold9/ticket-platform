package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConnectionLimit(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Listener = limitedListener{server.Listener, make(chan struct{}, 2)}
	server.Start()
	defer server.Close()
	ask := func() net.Conn {
		c, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte("GET / HTTP/1.1\r\nHost: shop\r\n\r\n"))
		return c
	}
	answered := func(c net.Conn, wait time.Duration) bool {
		c.SetReadDeadline(time.Now().Add(wait))
		_, err := c.Read(make([]byte, 1))
		return err == nil
	}
	first, second, third := ask(), ask(), ask()
	defer second.Close()
	defer third.Close()
	if !answered(first, 5*time.Second) || !answered(second, 5*time.Second) {
		t.Fatal("no answer below the limit")
	}
	if answered(third, 300*time.Millisecond) {
		t.Fatal("a third connection was served, the limit is 2")
	}
	first.Close()
	if !answered(third, 5*time.Second) {
		t.Fatal("the third connection was not served after the first had left")
	}
}
