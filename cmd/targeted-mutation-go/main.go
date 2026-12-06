package main

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/t-k/targeted-mutation-go/internal/cli"
)

// shutdownSignals cancel the campaign so child process groups (which run in
// their own process groups and therefore never see terminal signals) are torn
// down. SIGHUP covers a closed terminal or a dropped SSH session; SIGQUIT
// (Ctrl-\) would otherwise kill the CLI without cleanup.
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

func main() {
	ctx, stop := notifyShutdown(context.Background())
	status := cli.Execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}

// notifyShutdown returns a context cancelled by the first shutdown signal.
// After that signal the handlers are released, so a second signal takes its
// default action and terminates the CLI immediately (e.g. a second Ctrl-C
// while cleanup or an after-abnormal-exit hook is still running).
func notifyShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, shutdownSignals...)
	finished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-finished:
			return
		}
		select {
		case <-finished:
			return
		default:
		}
		// After a hangup, stdout/stderr may be a closed pipe; writing to it
		// would raise SIGPIPE and kill the CLI before cleanup completes.
		// Handling SIGPIPE turns those writes into EPIPE errors instead.
		// signal.Notify (unlike signal.Ignore) is not inherited across exec.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
		stop()
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() { close(finished) })
		stop()
	}
}
