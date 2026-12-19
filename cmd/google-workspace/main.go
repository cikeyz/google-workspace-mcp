package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/cikeyz/google-workspace-mcp/internal/mcpserver"
)

func main() {
	if isVersionCommand(os.Args[1:]) {
		fmt.Fprintln(os.Stdout, mcpserver.Version)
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
