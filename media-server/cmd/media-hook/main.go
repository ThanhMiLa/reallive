package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"reallive/media-server/internal/entrypoint"
	"reallive/media-server/internal/healthcheck"
	"reallive/media-server/internal/hook"
)

func main() {
	os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr))
}

func run(
	args []string,
	lookupEnv func(string) (string, bool),
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Media hook failed; reason=invalid-command")
		return 1
	}

	switch args[0] {
	case "entrypoint":
		childArgs := args[1:]
		if len(childArgs) > 0 && childArgs[0] == "--" {
			childArgs = childArgs[1:]
		}
		return entrypoint.Run(entrypoint.Options{
			ChildCommand: childArgs,
			LookupEnv:    lookupEnv,
			Stdin:        stdin,
			Stdout:       stdout,
			Stderr:       stderr,
		})

	case "hook":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "Media hook failed; reason=invalid-action")
			return 1
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		runner := &hook.Runner{
			Stderr: stderr,
		}
		return runner.Run(ctx, args[1], lookupEnv)

	case "healthcheck":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "Media healthcheck failed; reason=invalid-args")
			return 1
		}
		if err := healthcheck.Check(
			healthcheck.DefaultReadyFile,
			healthcheck.DefaultAddresses,
			healthcheck.DefaultDialTimeout,
		); err != nil {
			return 1
		}
		return 0

	default:
		fmt.Fprintln(stderr, "Media hook failed; reason=invalid-command")
		return 1
	}
}
