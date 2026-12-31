package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/config"
	syncpkg "github.com/jasonm4130-labs/gphotos-takeout-sync/internal/sync"
)

func main() {
	if err := runCLI(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "%s [gphotos-sync] FAILED: %v\n", time.Now().UTC().Format(time.RFC3339), err)
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	var sourceArg string
	if len(args) > 0 {
		switch args[0] {
		case "sync":
			if len(args) > 1 {
				sourceArg = args[1]
			}
			if len(args) > 2 {
				return fmt.Errorf("unexpected extra arguments: %v", args[2:])
			}
		case "drive", "local":
			sourceArg = args[0]
			if len(args) > 1 {
				return fmt.Errorf("unexpected extra arguments: %v", args[1:])
			}
		default:
			return fmt.Errorf("usage: gphotos-takeout-sync sync [drive|local]")
		}
	}

	cfg, err := config.Load(sourceArg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return syncpkg.Run(ctx, cfg)
}
