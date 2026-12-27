// Command api runs the ledger HTTP API on 127.0.0.1:8088 and the webhook
// delivery engine alongside it.
//
//	cp .env.example .env   # then set LEDGER_API_KEY in .env
//	go run ./cmd/api
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jacobhtkh/go-fintech-demo/internal/ledger"
	"github.com/jacobhtkh/go-fintech-demo/internal/webhook"
	"github.com/joho/godotenv"
	"golang.org/x/sync/errgroup"
)

// main only sets up logging and turns run's error into an exit code. All the
// work happens in run, so its deferred cleanups (closing the pool) always run:
// os.Exit skips deferred calls.
func main() {
	slog.SetDefault(slog.New(requestIDHandler{slog.NewJSONHandler(os.Stdout, nil)}))
	if err := run(context.Background()); err != nil {
		slog.Error("api stopped", "err", err)
		os.Exit(1)
	}
}

// config is everything the API reads from its environment.
type config struct {
	apiKey      string
	databaseURL string
}

// loadConfig reads the environment and fails closed: both settings are
// required, so the API refuses to start rather than guess. A .env file in the
// working directory is loaded first if present (local development only);
// variables already set in the real environment always win over it.
func loadConfig() (config, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return config{}, fmt.Errorf("load .env: %w", err)
	}
	apiKey := strings.TrimSpace(os.Getenv("LEDGER_API_KEY"))
	if apiKey == "" {
		return config{}, errors.New("LEDGER_API_KEY must be set, e.g. export LEDGER_API_KEY=$(openssl rand -hex 32)")
	}
	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if databaseURL == "" {
		return config{}, errors.New("DATABASE_URL must be set; for local development run: cp .env.example .env")
	}
	return config{apiKey: apiKey, databaseURL: databaseURL}, nil
}

// sessionTimeouts are Postgres settings sent on every pooled connection. All
// are well under the 30s idempotency lease, so a stuck request fails and
// releases its key long before another request could take the lease over.
var sessionTimeouts = map[string]string{
	"lock_timeout":                        "5s",  // stop waiting for a FOR UPDATE row lock
	"statement_timeout":                   "10s", // cancel any single query that runs too long
	"idle_in_transaction_session_timeout": "15s", // end a transaction left open doing nothing
}

// openPool connects to Postgres and pings it, so a wrong DATABASE_URL or a
// stopped database fails at startup rather than on the first request.
func openPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	maps.Copy(poolConfig.ConnConfig.RuntimeParams, sessionTimeouts)

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// listenAddress is loopback only: the demo is protected by a single static API
// key, so it must not be reachable from other machines on the network.
const listenAddress = "127.0.0.1:8088"

// requestTimeout bounds each request's work. Handlers pass r.Context() down to
// every query, so when it expires pgx cancels the query and the transfer rolls
// back. 15s plus the 2s key release stays well inside the 30s lease.
const requestTimeout = 15 * time.Second

// withRequestTimeout gives each request a context that expires after
// requestTimeout. http.Server's own timeouts only limit network reads and
// writes; they never cancel the handler's context.
func withRequestTimeout(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requestIDKey is the context key for the request ID. An unexported struct
// type means no other package's context values can collide with it.
type requestIDKey struct{}

// withRequestID tags each request with an ID: the client's X-Request-ID if it
// sent a valid one, otherwise a new UUID. The ID goes into the context, so
// every log line for the request carries it, and back to the client in the
// X-Request-ID header, so they can quote it when reporting a problem.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// validRequestID accepts 1 to 64 visible ASCII characters, so a client can't
// put spaces, control characters or huge values into our logs.
func validRequestID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := range len(id) {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// requestIDHandler wraps a slog.Handler and adds request_id to every record
// logged with a context that carries one, e.g. slog.ErrorContext(r.Context(),
// ...) in the ledger handlers. Embedding passes the other methods through.
type requestIDHandler struct{ slog.Handler }

func (h requestIDHandler) Handle(ctx context.Context, record slog.Record) error {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		record.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, record)
}

// WithAttrs and WithGroup re-wrap the result: the embedded versions would
// return the bare inner handler and silently drop request IDs.
func (h requestIDHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return requestIDHandler{h.Handler.WithAttrs(attrs)}
}

func (h requestIDHandler) WithGroup(name string) slog.Handler {
	return requestIDHandler{h.Handler.WithGroup(name)}
}

// newServer builds the HTTP server. Each request is tagged with an ID first
// (so even a 401 has one), then the API key is checked, then the request
// timeout applies, then the mux picks the route. Ledger and webhook routes
// share the one mux, so RequireAPIKey protects them all. The server timeouts
// stop slow or stalled clients from holding connections open.
func newServer(pool *pgxpool.Pool, apiKey string) *http.Server {
	mux := http.NewServeMux()
	ledger.NewHandler(ledger.NewService(pool)).RegisterRoutes(mux)
	webhook.NewHandler(pool, []string{ledger.EventTransferSettled}).RegisterRoutes(mux)
	return &http.Server{
		Addr:              listenAddress,
		Handler:           withRequestID(ledger.RequireAPIKey(apiKey, withRequestTimeout(mux))),
		ReadHeaderTimeout: 5 * time.Second,  // headers must arrive promptly (stops Slowloris)
		ReadTimeout:       10 * time.Second, // the whole request, body included
		WriteTimeout:      20 * time.Second, // longer than requestTimeout, so a timed-out request still gets its 500
		IdleTimeout:       60 * time.Second, // close keep-alive connections left unused
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}
}

// shutdownTimeout is how long in-flight requests get to finish after a
// shutdown signal. It is longer than requestTimeout, so a request already
// running can complete (or time out and release its key) before we stop.
const shutdownTimeout = 20 * time.Second

// serve runs server until ctx is cancelled, then shuts it down gracefully:
// it stops accepting connections and waits for in-flight requests. The port
// is bound first, so "port in use" fails here before anything starts and
// "listening" is only logged once the port is really ours. errgroup returns
// the first error and cancels the group's ctx, so if Serve fails the shutdown
// goroutine wakes up and exits too.
func serve(ctx context.Context, server *http.Server) error {
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	slog.Info("listening", "addr", listener.Addr().String())

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		// Serve closes listener when it returns, including after Shutdown.
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil // ErrServerClosed: Shutdown was called, a normal exit
	})
	g.Go(func() error {
		<-ctx.Done()
		slog.Info("shutting down")
		// ctx is already cancelled, so the deadline needs a fresh context.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	})
	return g.Wait()
}

// run wires the API together and blocks until it shuts down. The HTTP server
// and the webhook engine run side by side in one errgroup. Ctrl+C (SIGINT) or
// SIGTERM (docker stop, Kubernetes) cancels ctx, and so does either component
// failing (e.g. the port is in use): both then shut down gracefully. Deferred
// calls run in reverse order, so the pool closes only after both have
// returned and no request or delivery can still be using it.
func run(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	slog.Info("connected to database")

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(ctx, newServer(pool, cfg.apiKey)) })
	g.Go(func() error { return webhook.NewEngine(pool, webhook.Config{}).Run(ctx) })
	if err := g.Wait(); err != nil {
		return err
	}
	slog.Info("shutdown complete")
	return nil
}
