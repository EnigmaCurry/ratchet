package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/EnigmaCurry/ratchet/internal/mcpclient"
)

func runMCP(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return mcpclient.Run(ctx, args, mcpclient.RunOptions{
		ProgramName: "ratchet mcp",
	})
}
