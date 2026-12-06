package main

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/cli"
)

// shutdownSignals cancel the campaign so child process groups (which run in
// their own process groups and therefore never see terminal signals) are torn
// down. SIGHUP covers a closed terminal or a dropped SSH session; SIGQUIT
// (Ctrl-\) would otherwise kill the CLI without cleanup.
func shutdownSignals() []os.Signal {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT}
	// A launcher such as nohup ignores SIGHUP so the run survives a hangup.
	// Registering a handler would override that choice.
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}

func main() {
	ctx, stop := notifyShutdown(context.Background(), forceExit)
	status := cli.Execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}

// forceExit runs on the second shutdown signal: it kills every running test,
// build and hook process group without waiting for the kill grace, then
// terminates the CLI with the signal's default action.
func forceExit(sig os.Signal) {
	campaign.KillActiveProcesses()
	signal.Reset()
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Signal(sig)
	}
	// Signal delivery is not possible for every signal on every platform
	// (e.g. os.Interrupt on Windows); exit with the conventional status.
	if s, ok := sig.(syscall.Signal); ok {
		os.Exit(128 + int(s))
	}
	os.Exit(1)
}

// notifyShutdown returns a context cancelled by the first shutdown signal. A
// second shutdown signal calls force, so the CLI can be ended immediately
// while cleanup or an after-abnormal-exit hook is still running.
func notifyShutdown(parent context.Context, force func(os.Signal)) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, shutdownSignals()...)
	finished := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
		case <-finished:
			return
		}
		// After a hangup, stdout/stderr may be a closed pipe; writing to it
		// would raise SIGPIPE and kill the CLI before cleanup completes.
		// Handling SIGPIPE turns those writes into EPIPE errors instead.
		// signal.Notify (unlike signal.Ignore) is not inherited across exec.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
		cancel()
		select {
		case sig := <-sigCh:
			force(sig)
		case <-finished:
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			close(finished)
			signal.Stop(sigCh)
		})
		cancel()
	}
}
