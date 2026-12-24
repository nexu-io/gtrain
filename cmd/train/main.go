// Command gtrain assembles, checks and delivers batches of Git changes.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/nexu-io/gtrain/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(cli.Options{Context: ctx, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}, os.Args[1:])
	stop()
	os.Exit(code)
}
