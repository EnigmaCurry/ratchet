// Command ratchet-mcp is the standalone Pod-side MCP CLI client built from
// internal/mcpclient and installed at /usr/local/bin/ratchet-mcp in the
// ratchet-sandbox image.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/EnigmaCurry/ratchet/internal/mcpclient"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	os.Exit(mcpclient.Run(ctx, os.Args[1:], mcpclient.RunOptions{
		ProgramName: "ratchet-mcp",
	}))
}
