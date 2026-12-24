package main

import (
	"net"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var connections = promauto.NewGauge(prometheus.GaugeOpts{Name: "shop_connections", Help: "Open connections of clients."})

// limitedListener keeps a crowd from filling the memory: every open connection costs some, also an idle
// one. Without a limit an overloaded replica was killed, came back into the same crowd and was killed
// again. Clients above the limit wait in the queue of the kernel until somebody leaves.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}

func (l limitedListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	connections.Inc()
	return &limitedConn{c, sync.OnceFunc(func() { connections.Dec(); <-l.slots })}, nil
}

type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}
