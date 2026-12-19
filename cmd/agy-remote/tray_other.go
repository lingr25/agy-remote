//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"agy-remote/internal/client"
)

func configurePlatformLog(_ string) func() { return func() {} }

func acquirePlatformInstanceLock(_ string) (func(), bool) { return func() {}, false }

func runPlatformLoop(launchURL string, _ func(), onQuit func()) {
	defer onQuit()
	fmt.Printf("agy-remote v%s\n", client.ClientVersion)
	fmt.Printf("Open in browser: %s\n", launchURL)
	fmt.Println("Press Ctrl+C to quit.")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	fmt.Println("\nShutting down...")
}
