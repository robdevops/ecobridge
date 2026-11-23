// Command ecobridge is EcoBridge, ecobot's chat features for signalbot:
// instant charts and Status from ecobot-mcp without the model, its alerts
// posted to the chats that turned them on (silently unless they turned
// the sound on), and on Telegram the period buttons, 🔄 and 🔔 under them
// and a keyboard in private chats.
//
// It is an MCP server on stdio (protocol 2025-06-18, newline-delimited
// JSON-RPC) that speaks signalbot's addon extension: signalbot starts it as
// a child process, calls its tools for its commands and for each press of
// its buttons, and reads its outbox for its posts and edits. It is also a
// client of ecobot-mcp (and of irrigation-mcp, for its alerts), over
// Streamable HTTP. Stdout carries nothing but the protocol. It keeps its
// state and its own log in ECO_STATE_DIR; the log never holds message
// text, a reading, a URL or the token.
//
// Every setting is an ECO_ variable, which signalbot passes to an addon
// server called eco; see README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/robdevops/ecobridge/internal/httpx"
)

// maxLog is the size past which the log is moved aside at start, keeping
// one old log.
const maxLog = 4 << 20

func main() { os.Exit(run()) }

func run() int {
	// Stdout is the protocol's: anything else printed by mistake goes to
	// stderr, which signalbot counts but never logs.
	stdout := os.Stdout
	os.Stdout = os.Stderr
	cfg, err := loadConfig(os.Getenv)
	if err == nil {
		err = checkDir(cfg.StateDir)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ecobridge: %v\n", err)
		return 1
	}
	debug.SetMemoryLimit(cfg.MemLimit)
	logger, closeLog, err := openLog(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ecobridge: %v\n", err)
		return 1
	}
	defer closeLog()
	s, err := newServer(cfg, time.Now, httpx.Client(4), logger)
	if err != nil {
		logger.Printf("can't start: %v", err)
		fmt.Fprintf(os.Stderr, "ecobridge: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	s.base = ctx
	polled := make(chan struct{})
	go func() { defer close(polled); s.watchAlerts(ctx, pollEvery) }()
	done := make(chan error, 1)
	go func() { done <- s.srv.Run(ctx, os.Stdin, stdout) }()
	ran := false
	select {
	case err = <-done:
		ran = true
	case <-ctx.Done():
	}
	stop()
	// Run returns promptly once ctx ends, its calls cancelled and waited
	// for; after it no press starts a redraw, so the presses' WaitGroup is
	// waited on with none being added. The alert poller is joined too, so
	// the last save has its mark with the posts it queued.
	if !ran {
		if err = <-done; errors.Is(err, context.Canceled) {
			err = nil
		}
	}
	<-polled
	s.bg.Wait()
	s.save()
	if err != nil {
		logger.Printf("stopped: %v", err)
		return 1
	}
	logger.Printf("stopped")
	return 0
}

// openLog opens EcoBridge's own log, ecobridge.log in dir, moving a large
// one aside to ecobridge.log.1 first.
func openLog(dir string) (*log.Logger, func(), error) {
	path := filepath.Join(dir, "ecobridge.log")
	if st, err := os.Stat(path); err == nil && st.Size() > maxLog {
		os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("can't open its log in ECO_STATE_DIR: %v", err)
	}
	return log.New(f, "", log.LstdFlags), func() { f.Close() }, nil
}
