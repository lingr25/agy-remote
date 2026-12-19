package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"agy-remote/internal/server"
)

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envIntOr(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func defaultOAuthSrc() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	}
	return ""
}

func defaultAuthPath(dataDir string) string {
	return filepath.Join(dataDir, "auth_state.json")
}

func readPassword(prompt string, fromStdin bool) (string, error) {
	if fromStdin {
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			return "", fmt.Errorf("empty stdin")
		}
		return strings.TrimRight(sc.Text(), "\r\n"), nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("stdin is not a terminal; pass --password-stdin")
	}
	fmt.Fprint(os.Stderr, prompt)
	b1, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Confirm password: ")
	b2, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(b1) != string(b2) {
		return "", fmt.Errorf("passwords do not match")
	}
	return string(b1), nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "serve":
		runServe(args)
	case "slot":
		runSlot(args)
	case "session":
		runSession(args)
	case "usage":
		runUsage(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", sub)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `agy-remote-server — Remote ACP + reverse-MCP WSS bridge for Antigravity CLI

Usage:
  agy-remote-server serve [flags]
  agy-remote-server slot <add|passwd|disable|enable|delete|list> [flags] [name]
  agy-remote-server session <list|revoke> [flags]
  agy-remote-server usage [--data-dir dir] [--slot name] [--json]`)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfg := server.Config{}
	fs.StringVar(&cfg.ListenAddr, "listen", envOr("AGY_REMOTE_LISTEN", "127.0.0.1:8624"), "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", envOr("AGY_REMOTE_DATA_DIR", "/var/lib/agy-remote"), "Auth state and usage data directory")
	fs.StringVar(&cfg.HomeDir, "home-dir", envOr("AGY_REMOTE_HOME_DIR", "/var/lib/agy-remote/base-home"), "Base HOME for agy usage/fallback")
	fs.StringVar(&cfg.HomesDir, "homes-dir", envOr("AGY_REMOTE_HOMES_DIR", "/var/lib/agy-remote/homes"), "Per-slot isolated HOME parent directory")
	fs.StringVar(&cfg.ReleasesDir, "releases-dir", envOr("AGY_REMOTE_RELEASES_DIR", ""), "Directory holding client binaries and manifest.json (default <data-dir>/releases)")
	fs.StringVar(&cfg.WorkspaceDir, "workspace-dir", envOr("AGY_REMOTE_WORKSPACE_DIR", "/var/lib/agy-remote/workspace"), "Empty relay cwd for agy")
	fs.StringVar(&cfg.AgyBin, "agy-bin", envOr("AGY_REMOTE_BIN", "agy"), "Path to agy executable or wrapper")
	fs.StringVar(&cfg.OAuthTokenSrc, "oauth-token-src", envOr("AGY_REMOTE_OAUTH_SRC", defaultOAuthSrc()), "Optional existing agy oauth token file to symlink into slot HOMEs (never read)")
	graceStr := fs.String("grace", envOr("AGY_REMOTE_GRACE", "5m"), "Grace period to keep agy alive after WS disconnect")
	fs.IntVar(&cfg.MaxActiveSlots, "max-slots", envIntOr("AGY_REMOTE_MAX_SLOTS", 4), "Maximum concurrent active slot agy processes")
	_ = fs.Parse(args)

	grace, err := time.ParseDuration(*graceStr)
	if err != nil {
		log.Fatalf("invalid --grace: %v", err)
	}
	cfg.GracePeriod = grace

	store, err := server.OpenAuthStore(defaultAuthPath(cfg.DataDir))
	if err != nil {
		log.Fatalf("open auth store: %v", err)
	}
	bridge, err := server.NewBridge(cfg, store)
	if err != nil {
		log.Fatalf("init bridge: %v", err)
	}
	defer bridge.Shutdown()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           bridge.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("[server] v%s listening on http://%s (agy=%s homes=%s max_slots=%d ws=%s)", server.ServerVersion, cfg.ListenAddr, cfg.AgyBin, cfg.HomesDir, cfg.MaxActiveSlots, cfg.WorkspaceDir)
		errCh <- srv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		log.Printf("[server] received %s, shutting down", sig)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("[server] listen error: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func runSlot(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agy-remote-server slot <add|passwd|disable|enable|delete|list> [--data-dir dir] [--password-stdin] <name>")
		os.Exit(2)
	}
	act := args[0]
	fs := flag.NewFlagSet("slot "+act, flag.ExitOnError)
	dataDir := fs.String("data-dir", envOr("AGY_REMOTE_DATA_DIR", "/var/lib/agy-remote"), "Auth state directory")
	pwStdin := fs.Bool("password-stdin", false, "Read password from stdin")
	_ = fs.Parse(args[1:])

	store, err := server.OpenAuthStore(defaultAuthPath(*dataDir))
	if err != nil {
		log.Fatalf("open auth store: %v", err)
	}
	switch act {
	case "list":
		for _, sl := range store.ListSlots() {
			status := "active"
			if sl.Disabled {
				status = "disabled"
			}
			fmt.Printf("%-20s %-10s updated=%s\n", sl.Name, status, sl.UpdatedAt.Format(time.RFC3339))
		}
	case "add", "passwd":
		if fs.NArg() != 1 {
			log.Fatalf("slot %s requires <name>", act)
		}
		name := fs.Arg(0)
		pw, err := readPassword("Password (min 10 chars): ", *pwStdin)
		if err != nil {
			log.Fatal(err)
		}
		if act == "add" {
			err = store.AddSlot(name, pw)
		} else {
			err = store.SetPassword(name, pw)
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("ok: slot %q %sed\n", name, act)
	case "disable", "enable":
		if fs.NArg() != 1 {
			log.Fatalf("slot %s requires <name>", act)
		}
		if err := store.SetDisabled(fs.Arg(0), act == "disable"); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("ok: slot %q %sd\n", fs.Arg(0), act)
	case "delete":
		if fs.NArg() != 1 {
			log.Fatalf("slot delete requires <name>")
		}
		if err := store.DeleteSlot(fs.Arg(0)); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("ok: slot %q deleted\n", fs.Arg(0))
	default:
		log.Fatalf("unknown slot action: %s", act)
	}
}

func runSession(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agy-remote-server session <list|revoke> [--data-dir dir]")
		os.Exit(2)
	}
	act := args[0]
	fs := flag.NewFlagSet("session "+act, flag.ExitOnError)
	dataDir := fs.String("data-dir", envOr("AGY_REMOTE_DATA_DIR", "/var/lib/agy-remote"), "Auth state directory")
	sid := fs.String("id", "", "Session ID to revoke")
	slot := fs.String("slot", "", "Slot name to revoke")
	all := fs.Bool("all", false, "Revoke all sessions")
	_ = fs.Parse(args[1:])

	store, err := server.OpenAuthStore(defaultAuthPath(*dataDir))
	if err != nil {
		log.Fatalf("open auth store: %v", err)
	}
	switch act {
	case "list":
		for _, s := range store.ListSessions("", nil) {
			fmt.Printf("%-28s slot=%-12s last=%s exp=%s device=%q\n", s.SessionID, s.Slot, s.LastUsedAt, s.ExpiresAt, s.DeviceLabel)
		}
	case "revoke":
		if *sid == "" && *slot == "" && !*all {
			log.Fatal("pass --id, --slot, or --all")
		}
		revoked, err := store.RevokeSessions(*sid, *slot, *all, "")
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("ok: revoked %d session(s)\n", len(revoked))
	default:
		log.Fatalf("unknown session action: %s", act)
	}
}

func runUsage(args []string) {
	fs := flag.NewFlagSet("usage", flag.ExitOnError)
	dataDir := fs.String("data-dir", envOr("AGY_REMOTE_DATA_DIR", "/var/lib/agy-remote"), "Data directory containing usage.jsonl")
	slot := fs.String("slot", "", "Optional slot name filter")
	asJSON := fs.Bool("json", false, "Output JSON")
	_ = fs.Parse(args)

	store, err := server.OpenUsageStore(filepath.Join(*dataDir, "usage.jsonl"))
	if err != nil {
		log.Fatalf("open usage store: %v", err)
	}
	now := time.Now()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if *slot != "" {
			_ = enc.Encode(store.SummaryForSlot(*slot, now))
		} else {
			_ = enc.Encode(store.SummaryAll(now))
		}
		return
	}
	rows := store.SummaryAll(now)
	if *slot != "" {
		rows = append(rows[:0], store.SummaryForSlot(*slot, now))
	}
	if len(rows) == 0 {
		fmt.Println("(no usage recorded yet)")
		return
	}
	fmt.Printf("%-16s %14s %14s %14s %14s\n", "SLOT", "5H (turns)", "7D (turns)", "30D (turns)", "TOTAL (turns)")
	for _, r := range rows {
		fmt.Printf("%-16s %14s %14s %14s %14s\n",
			r.Slot,
			fmt.Sprintf("%d (%d)", r.FiveHour.Tokens.TotalTokens, r.FiveHour.Turns),
			fmt.Sprintf("%d (%d)", r.Weekly.Tokens.TotalTokens, r.Weekly.Turns),
			fmt.Sprintf("%d (%d)", r.Monthly.Tokens.TotalTokens, r.Monthly.Turns),
			fmt.Sprintf("%d (%d)", r.Total.Tokens.TotalTokens, r.Total.Turns),
		)
	}
}
