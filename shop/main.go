// Command shop sells tickets over HTTP. All state is in PostgreSQL, so replicas can come and go.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func env(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return fallback
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	key := []byte(os.Getenv("TOKEN_KEY"))
	if len(key) < 32 {
		return errors.New("TOKEN_KEY must have at least 32 characters")
	}
	if len(os.Args) == 3 && os.Args[1] == "token" { // shop token BUYER
		if !buyerName.MatchString(os.Args[2]) {
			return errors.New("a buyer name has 1 to 64 letters, digits, - or _")
		}
		fmt.Println(signToken(key, os.Args[2], time.Now().Add(time.Hour)))
		return nil
	}

	config, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("DATABASE_URL is missing or invalid") // the original error may contain the password
	}
	config.MaxConns = int32(env("DB_CONNECTIONS", 10))
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return err
	}
	defer db.Close()
	store := &Store{db: db, hold: time.Duration(env("HOLD_SECONDS", 300)) * time.Second,
		admitPerSecond: env("ADMIT_PER_SECOND", 50), networkLimit: env("NETWORK_LIMIT", 20)}
	// The database may be starting too, or be busy for a moment.
	for start := time.Now(); ; {
		err := store.Migrate(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil || time.Since(start) > 45*time.Second {
			return err
		}
		time.Sleep(time.Second)
	}

	if len(os.Args) == 4 && os.Args[1] == "demo" { // shop demo SEATS SECONDS_UNTIL_THE_SALE
		seats, err := strconv.Atoi(os.Args[2])
		seconds, err2 := strconv.Atoi(os.Args[3])
		if err != nil || err2 != nil || seats < 1 {
			return errors.New("usage: shop demo SEATS SECONDS_UNTIL_THE_SALE")
		}
		now := time.Now()
		id, err := store.CreateEvent(ctx, Event{Name: "Demo concert", PriceCents: 4500,
			DrawAt: now.Add(time.Duration(seconds) * time.Second / 2), SaleStartsAt: now.Add(time.Duration(seconds) * time.Second), StartsAt: now.AddDate(0, 1, 0)}, seats)
		if err == nil {
			fmt.Println(id)
		}
		return err
	}
	if len(os.Args) > 1 {
		return errors.New("usage: shop [demo SEATS SECONDS_UNTIL_THE_SALE | token BUYER]")
	}

	server := NewServer(store, key, os.Getenv("CLIENT_ADDRESS_HEADER"), env("MAX_IN_FLIGHT", 200))
	if err := server.refresh(ctx); err != nil { // before the first visitor
		slog.Error("no list of events yet", "error", err)
	}
	go everySecond(ctx, "refresh the list of events", server.refresh)
	public := &http.Server{Addr: ":8080", Handler: server.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8 << 10}
	// Metrics and probes have their own port, so they are never exposed with the shop.
	internal := http.NewServeMux()
	internal.Handle("GET /metrics", promhttp.Handler())
	internal.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	// Readiness does not ask the database. All replicas share it, so its failure would remove them all at
	// once, and a full connection pool would remove the busiest ones and push their load onto the rest.
	internal.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ctx.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	admin := &http.Server{Addr: ":9090", Handler: internal, ReadHeaderTimeout: 5 * time.Second}

	listener, err := net.Listen("tcp", public.Addr)
	if err != nil {
		return err
	}
	go store.AdvanceForever(ctx)
	failed := make(chan error, 2)
	go func() {
		failed <- public.Serve(limitedListener{listener, make(chan struct{}, env("MAX_CONNECTIONS", 4000))})
	}()
	go func() { failed <- admin.ListenAndServe() }()
	slog.Info("listening", "address", public.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Kubernetes needs a moment to stop sending new connections here.
	time.Sleep(time.Duration(env("DRAIN_SECONDS", 3)) * time.Second)
	deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = public.Shutdown(deadline)
	admin.Close()
	slog.Info("stopped")
	return err
}
