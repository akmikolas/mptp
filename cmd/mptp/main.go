// Command mptp is a multi-path tunnel proxy: it keeps several encrypted
// channels between home and a public relay, probes their throughput, and only
// forwards traffic over fast ones.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
	"github.com/akmikolas/mptp/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "server":
		runServer(os.Args[2:])
	case "client":
		runClient(os.Args[2:])
	case "check":
		runCheck(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("mptp %s\n", version.Version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `mptp %s - multi-path tunnel proxy

Usage:
  mptp server -c <config.toml>   # relay side (like frps)
  mptp client -c <config.toml>   # bridge side (like frpc)
  mptp check  -c <config.toml>   # validate config and print a summary
  mptp version

`, version.Version)
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	if v := os.Getenv("MPTP_LOG_LEVEL"); v != "" {
		_ = level.UnmarshalText([]byte(v))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func runServer(args []string) {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	cfgPath := fs.String("c", "", "path to server config file")
	_ = fs.Parse(args)
	if *cfgPath == "" {
		fail("server: -c is required")
	}
	cfg, err := config.LoadServer(*cfgPath)
	if err != nil {
		fail("server: %v", err)
	}
	log := newLogger()
	log = log.With("component", "server")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := server.New(cfg, log).Run(ctx); err != nil {
		log.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func runClient(args []string) {
	fs := flag.NewFlagSet("client", flag.ExitOnError)
	cfgPath := fs.String("c", "", "path to client config file")
	_ = fs.Parse(args)
	if *cfgPath == "" {
		fail("client: -c is required")
	}
	cfg, err := config.LoadClient(*cfgPath)
	if err != nil {
		fail("client: %v", err)
	}
	log := newLogger()
	log = log.With("component", "client")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := client.New(cfg, log).Run(ctx); err != nil {
		log.Error("client exited with error", "err", err)
		os.Exit(1)
	}
}

func runCheck(args []string) {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	cfgPath := fs.String("c", "", "path to config file")
	mode := fs.String("mode", "auto", "server|client|auto")
	_ = fs.Parse(args)
	if *cfgPath == "" {
		fail("check: -c is required")
	}

	var raw map[string]any
	if _, err := toml.DecodeFile(*cfgPath, &raw); err != nil {
		fail("check: parse %v: %v", *cfgPath, err)
	}
	if *mode == "auto" {
		if _, ok := raw["channel_listen"]; ok {
			*mode = "server"
		} else if _, ok := raw["proxies"]; ok {
			*mode = "client"
		} else {
			fail("check: cannot detect config type (use -mode)")
		}
	}
	switch *mode {
	case "server":
		cfg, err := config.LoadServer(*cfgPath)
		if err != nil {
			fail("check: %v", err)
		}
		fmt.Printf("ok: server config %s\n", filepath.Clean(*cfgPath))
		fmt.Printf("  channel_listen=%s pool=%d probe=%dKB threshold=%.0fMbps\n",
			cfg.ChannelListen, cfg.PoolSize, cfg.ProbeBytes/1024, cfg.ProbeThresholdMbps)
		for _, l := range cfg.Listeners {
			fmt.Printf("  listener %-12s %s\n", l.Name, l.Listen)
		}
	case "client":
		cfg, err := config.LoadClient(*cfgPath)
		if err != nil {
			fail("check: %v", err)
		}
		fmt.Printf("ok: client config %s\n", filepath.Clean(*cfgPath))
		fmt.Printf("  server=%s socks5=%q pool=%d\n", cfg.ServerAddr, cfg.Socks5, cfg.PoolSize)
		for _, p := range cfg.Proxies {
			fmt.Printf("  proxy %-12s %s\n", p.Name, p.Local)
		}
	default:
		fail("check: unknown mode %q", *mode)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
