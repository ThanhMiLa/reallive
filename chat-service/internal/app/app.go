package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"reallive/chat-service/internal/access"
	"reallive/chat-service/internal/auth"
	"reallive/chat-service/internal/chat"
	"reallive/chat-service/internal/clients"
	"reallive/chat-service/internal/config"
	"reallive/chat-service/internal/repo"
	"reallive/chat-service/internal/roomqueue"
	"reallive/chat-service/internal/router"
	"reallive/chat-service/internal/ws"
)

const defaultShutdownTimeout = 15 * time.Second

// App wires together persistence, auth, domain services, WebSocket hub, and HTTP server.
type App struct {
	cfg     config.Config
	repo    *repo.Repository
	auth    *auth.Service
	clients *clients.Client
	access  *access.Service
	queue   *roomqueue.Queue
	chat    *chat.Service
	hub     *ws.Hub
	handler http.Handler

	mu           sync.Mutex
	httpServer   *http.Server
	listenerAddr string
	serveErrCh   chan error
	shutdownOnce sync.Once
}

// New initializes all chat-service components and connects to MongoDB.
func New(ctx context.Context, cfg config.Config) (*App, error) {
	repository, err := repo.Connect(ctx, cfg.MongoURI, cfg.MongoDatabase)
	if err != nil {
		return nil, err
	}

	authSvc := auth.NewService(cfg)
	clientsSvc := clients.NewClient(cfg)
	accessSvc := access.NewService(clientsSvc)
	queue := roomqueue.New()
	chatSvc := chat.NewService(authSvc, accessSvc, clientsSvc, repository, queue)
	hub := ws.NewHub(authSvc, accessSvc, chatSvc, queue)
	wsHandler := ws.NewHandler(cfg.AllowedOrigins, authSvc, hub)

	handler := router.New(router.Deps{
		AllowedOrigins: cfg.AllowedOrigins,
		History:        chatSvc,
		Database:       repository,
		Redis:          authSvc,
		WSHandler:      wsHandler,
	})

	return &App{
		cfg:     cfg,
		repo:    repository,
		auth:    authSvc,
		clients: clientsSvc,
		access:  accessSvc,
		queue:   queue,
		chat:    chatSvc,
		hub:     hub,
		handler: handler,
	}, nil
}

// Ready validates MongoDB replica-set and required index readiness.
func (a *App) Ready(ctx context.Context) error {
	return a.repo.Ready(ctx)
}

// Handler returns the root HTTP handler.
func (a *App) Handler() http.Handler {
	return a.handler
}

// Repo returns the MongoDB repository (used by integration tests and index helpers).
func (a *App) Repo() *repo.Repository {
	return a.repo
}

// Auth returns the authentication service.
func (a *App) Auth() *auth.Service {
	return a.auth
}

// Access returns the channel/session access cache service.
func (a *App) Access() *access.Service {
	return a.access
}

// Addr returns the bound TCP address after Start succeeds.
func (a *App) Addr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.listenerAddr
}

// BaseURL returns the HTTP origin of the running server.
func (a *App) BaseURL() string {
	return "http://" + a.Addr()
}

// WSURL returns the WebSocket endpoint URL of the running server.
func (a *App) WSURL() string {
	return fmt.Sprintf("ws://%s/chat/ws", a.Addr())
}

// ServeErr returns a channel receiving any unexpected HTTP server failure.
func (a *App) ServeErr() <-chan error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serveErrCh
}

// Start binds listenAddr (or cfg.Host:cfg.Port when empty) and starts serving HTTP and WebSocket traffic.
func (a *App) Start(listenAddr string) error {
	if listenAddr == "" {
		listenAddr = net.JoinHostPort(a.cfg.Host, strconv.Itoa(a.cfg.Port))
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)

	a.mu.Lock()
	a.httpServer = srv
	a.listenerAddr = ln.Addr().String()
	a.serveErrCh = errCh
	a.mu.Unlock()

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	slog.Info("chat-service listening", "addr", ln.Addr().String())
	return nil
}

// Shutdown gracefully closes the WebSocket hub, drains the HTTP server, and disconnects Redis and MongoDB.
func (a *App) Shutdown(ctx context.Context) error {
	var finalErr error
	a.shutdownOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		shutdownCtx, cancel := context.WithTimeout(ctx, defaultShutdownTimeout)
		defer cancel()

		var errs []error
		record := func(err error) {
			if err != nil {
				errs = append(errs, err)
			}
		}

		// 1. Close WebSocket hub first so active sockets drain cleanly.
		record(a.hub.Close(shutdownCtx))

		// 2. Shutdown HTTP server.
		a.mu.Lock()
		srv := a.httpServer
		a.mu.Unlock()
		if srv != nil {
			record(srv.Shutdown(shutdownCtx))
		}

		// 3. Disconnect Redis and MongoDB.
		record(a.auth.Close())
		record(a.repo.Disconnect(shutdownCtx))

		finalErr = errors.Join(errs...)
	})
	return finalErr
}
