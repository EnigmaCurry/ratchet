package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/mattn/go-isatty"
)

// catchServeSignals keeps SIGHUP from killing the server. It
// returns the channel SIGHUP arrives on and what to do when the server's
// terminal is closed, nil when it does not run in one.
func catchServeSignals() (hup <-chan os.Signal, terminalClosed func()) {
	// Started with SIGHUP ignored (nohup) means it must outlive the terminal,
	// even where nohup leaves stdin on it. Check before Notify changes it.
	if !signal.Ignored(syscall.SIGHUP) && runsInTerminal(os.Stdin, os.Stderr) {
		terminalClosed = stopLikeSIGTERM
	}
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	return hupCh, terminalClosed
}

// runsInTerminal reports whether stdin or stderr is a terminal.
func runsInTerminal(stdin, stderr *os.File) bool {
	return isatty.IsTerminal(stdin.Fd()) || isatty.IsTerminal(stderr.Fd())
}

// stopLikeSIGTERM sends this process a SIGTERM, so that it stops the same way
// at every stage of start-up and while serving.
func stopLikeSIGTERM() {
	p, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = p.Signal(syscall.SIGTERM)
	}
	if err != nil {
		log.Fatalf("ratchet: stop after SIGHUP: %v", err)
	}
}
