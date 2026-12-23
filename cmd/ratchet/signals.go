package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/mattn/go-isatty"
)

// catchServeSignals keeps SIGHUP and SIGPIPE from killing the server. It
// returns the channel SIGHUP arrives on and what to do when the server's
// terminal is closed, nil when it does not run in one or must outlive it.
func catchServeSignals() (hup chan os.Signal, terminalClosed func()) {
	// Go kills a process that writes to a closed stdout or stderr pipe, so the
	// next log line would end the server once its log reader is gone. With
	// SIGPIPE caught the write just fails, and the log package drops the line.
	// Nothing reads the channel. signal.Ignore would do the same here, but
	// child processes (ssh, git) would inherit it.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	hup = make(chan os.Signal, 1)
	if signal.Ignored(syscall.SIGHUP) {
		// Started with nohup or the like: SIGHUP cannot kill the server, which
		// must outlive the terminal even where nohup leaves stdin on it. Leave
		// the signal ignored, because children inherit that but not a handler:
		// once caught, closing the terminal would kill running ssh and git.
		return hup, nil
	}
	if runsInTerminal(os.Stdin, os.Stderr) {
		terminalClosed = stopLikeSIGTERM
	}
	signal.Notify(hup, syscall.SIGHUP)
	return hup, terminalClosed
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
