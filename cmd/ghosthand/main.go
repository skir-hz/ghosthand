// Command ghosthand is the CLI, the background daemon (`__daemon`), and the sudo approval helper
// (`__sudo-prompt`) in one binary.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/skir-hz/ghosthand/internal/cli"
	"github.com/skir-hz/ghosthand/internal/daemon"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
	"github.com/skir-hz/ghosthand/internal/version"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	mode := ""
	if len(args) > 0 {
		mode = args[0]
	}
	if len(args) == 1 && (mode == "-V" || mode == "--version") {
		fmt.Printf("ghosthand %s\n", version.Version)
		return 0
	}
	if mode == "__sudo-prompt" {
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "ghosthand: __sudo-prompt takes no arguments")
			return sudoprompt.ExitError
		}
		return sudoprompt.Run(os.Stdin, os.Stdout)
	}
	// SIGTERM covers service managers and, on Windows, console close and logoff events.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if mode == "__daemon" {
		if err := daemon.Run(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "ghosthand daemon: %v\n", err)
			return 1
		}
		return 0
	}
	return cli.Main(ctx, args)
}
