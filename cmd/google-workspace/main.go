package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/auth"
	"github.com/cikeyz/google-workspace-mcp/internal/mcpserver"
	"github.com/cikeyz/google-workspace-mcp/internal/state"
)

func main() {
	if isVersionCommand(os.Args[1:]) {
		fmt.Fprintln(os.Stdout, mcpserver.Version)
		return
	}
	if handled, err := runAuthCommand(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	var runErr error
	switch {
	case len(args) > 0 && args[0] == "daemon":
		address := os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_ADDR")
		runErr = mcpserver.New().RunDaemon(ctx, address)
	case len(args) > 0 && args[0] == "shim":
		endpoint := os.Getenv("GOOGLE_WORKSPACE_MCP_DAEMON_URL")
		if endpoint == "" {
			endpoint = "http://127.0.0.1:8765/mcp"
		}
		runErr = mcpserver.RunStdioShim(ctx, endpoint, os.Stdin, os.Stdout)
	default:
		runErr = mcpserver.New().RunStdio(ctx)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		fmt.Fprintln(os.Stderr, runErr)
		os.Exit(1)
	}
}

func runAuthCommand(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	paths := state.Resolve(os.Args[0])
	switch args[0] {
	case "client-secret":
		if len(args) != 2 || args[1] == "" {
			return true, errors.New("usage: google-workspace client-secret <path>")
		}
		if err := auth.StoreClientSecret(paths, args[1]); err != nil {
			return true, err
		}
		fmt.Fprintln(os.Stdout, paths.ClientSecret)
		return true, nil
	case "auth-url":
		if len(args) != 1 {
			return true, errors.New("usage: google-workspace auth-url")
		}
		value, err := auth.AuthorizationURL(paths)
		if err != nil {
			return true, err
		}
		fmt.Fprintln(os.Stdout, value)
		return true, nil
	case "auth-code":
		if len(args) > 2 {
			return true, errors.New("usage: google-workspace auth-code [code-or-callback-url]")
		}
		value := ""
		if len(args) == 2 {
			value = args[1]
		} else {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return true, fmt.Errorf("read OAuth code from stdin: %w", err)
			}
			value = string(data)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := auth.ExchangeAuthCode(ctx, paths, value); err != nil {
			return true, err
		}
		fmt.Fprintln(os.Stdout, paths.Token)
		return true, nil
	case "auth-check":
		if len(args) != 1 {
			return true, errors.New("usage: google-workspace auth-check")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := auth.Check(ctx, paths); err != nil {
			return true, err
		}
		fmt.Fprintln(os.Stdout, "AUTHENTICATED")
		return true, nil
	default:
		return false, nil
	}
}

func isVersionCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "version", "--version", "-version":
		return true
	default:
		return false
	}
}
