package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"reallive/chat-service/internal/app"
	"reallive/chat-service/internal/config"
	"reallive/chat-service/internal/repo"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "db-indexes":
			return runDBIndexes(stdout, stderr)
		case "healthcheck":
			return runHealthcheck(args[1:])
		default:
			_, _ = fmt.Fprintf(stderr, "unknown command: %s\n", args[0])
			return 1
		}
	}
	return runServer()
}

func runServer() int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("chat-service configuration invalid", "error", err.Error())
		return 1
	}

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	application, err := app.New(startupCtx, cfg)
	if err != nil {
		cancelStartup()
		slog.Error("chat-service failed to initialize")
		return 1
	}

	if err := application.Ready(startupCtx); err != nil {
		cancelStartup()
		slog.Error("chat-service database readiness check failed", "error", err.Error())
		_ = application.Shutdown(context.Background())
		return 1
	}
	cancelStartup()

	if err := application.Start(""); err != nil {
		slog.Error("chat-service failed to listen")
		_ = application.Shutdown(context.Background())
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	exitCode := 0
	select {
	case <-sigCh:
	case serveErr := <-application.ServeErr():
		if serveErr != nil {
			slog.Error("chat-service HTTP server stopped unexpectedly")
			exitCode = 1
		}
	}

	if err := application.Shutdown(context.Background()); err != nil {
		slog.Warn("chat-service shutdown completed with warnings")
	}
	return exitCode
}

func runDBIndexes(stdout, stderr io.Writer) int {
	uri, dbName, err := config.LoadMongoURIForIndexes()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repository, err := repo.Connect(ctx, uri, dbName)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "failed to connect to MongoDB")
		return 1
	}
	defer func() {
		_ = repository.Disconnect(context.Background())
	}()

	if err := repository.EnsureIndexes(ctx); err != nil {
		_, _ = fmt.Fprintln(stderr, "failed to create chat indexes")
		return 1
	}

	_, _ = fmt.Fprintln(stdout, "Chat collections and indexes are ready")
	return 0
}

func runHealthcheck(args []string) int {
	ready := slices.Contains(args, "--ready")
	port := config.DefaultPort
	if rawPort, ok := os.LookupEnv("PORT"); ok {
		trimmed := strings.TrimSpace(rawPort)
		parsed, err := strconv.Atoi(trimmed)
		if err != nil || parsed < 1 || parsed > 65535 {
			return 1
		}
		port = parsed
	}

	path := "/internal/health/live"
	if ready {
		path = "/internal/health/ready"
	}
	target := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)

	client := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := client.Get(target)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0
	}
	return 1
}
