package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"agy-remote/internal/client"
)

func main() {
	log.SetFlags(log.LstdFlags)
	port := flag.Int("port", 0, "Local loopback HTTP port (0 = random available port)")
	dataDir := flag.String("data-dir", "", "Optional directory to store state.json (default: OS user config dir)")
	noOpen := flag.Bool("no-open", false, "Do not auto-open browser")
	flag.Parse()

	resolvedDir, err := client.ResolveDataDir(*dataDir)
	if err != nil {
		log.Fatalf("init data dir: %v", err)
	}
	closeLog := configurePlatformLog(resolvedDir)
	defer closeLog()

	// Single-instance guard: if another agy-remote is already running for this dataDir,
	// focus/open its existing browser URL and exit instead of spawning a duplicate tray/WS client.
	releaseLock, alreadyRunning := acquirePlatformInstanceLock(resolvedDir)
	defer releaseLock()
	if alreadyRunning {
		for i := 0; i < 20; i++ {
			if existingURL, ok := client.CheckExistingInstance(resolvedDir); ok {
				if !*noOpen {
					client.OpenURL(existingURL)
				} else {
					fmt.Printf("agy-remote already running: %s\n", existingURL)
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		log.Printf("another instance holds lock but did not respond; exiting")
		return
	}
	if existingURL, ok := client.CheckExistingInstance(resolvedDir); ok {
		if !*noOpen {
			client.OpenURL(existingURL)
		} else {
			fmt.Printf("agy-remote already running: %s\n", existingURL)
		}
		return
	}

	app, err := client.NewApp(resolvedDir)
	if err != nil {
		log.Fatalf("init client: %v", err)
	}

	launchURL, err := app.Start(*port, !*noOpen)
	if err != nil {
		log.Fatalf("start local UI: %v", err)
	}

	runPlatformLoop(
		launchURL,
		func() { client.OpenURL(launchURL) },
		func() { app.Close() },
	)
}
