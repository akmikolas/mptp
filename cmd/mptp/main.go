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
	"github.com/akmikolas/mptp/internal/transport"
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
	case "keygen":
		runKeygen()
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
  mptp keygen                    # generate a REALITY key pair and a short id
  mptp version

`, version.Version)
}

// runKeygen prints the values the transport section needs.
//
// The key pair belongs to the relay: the private key stays there, the public
// key goes into the bridge configuration. The short id is shared by both.
func runKeygen() {
	priv, pub, err := transport.GenerateKeyPair()
	if err != nil {
		fail("keygen: %v", err)
	}
	shortID, err := transport.GenerateShortID()
	if err != nil {
		fail("keygen: %v", err)
	}
	fmt.Printf("# relay side ([transport] of server.toml)\n")
	fmt.Printf("private_key = %q\n", priv)
	fmt.Printf("\n# bridge side ([transport] of client.toml)\n")
	fmt.Printf("public_key = %q\n", pub)
	fmt.Printf("\n# both sides\n")
	fmt.Printf("short_id = %q\n", shortID)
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

	// The embedded transport carries the channels to the bridge. It has to
	// come up first: it delivers every accepted connection to the relay's
	// channel listener.
	if cfg.Transport.Type != "" {
		tr, err := transport.NewServer(transportConfig(cfg.Transport, cfg.Token), cfg.ChannelListen)
		if err != nil {
			fail("server: %v", err)
		}
		defer tr.Close()
		log.Info("transport ready", "addr", tr.Addr(), "type", cfg.Transport.Type)
	}

	if err := server.New(cfg, log).Run(ctx); err != nil {
		log.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

// transportConfig turns the configuration of a transport section into the
// form the transport package expects.
//
// The user id of the transport is derived from the token: both ends already
// share the token, so asking for a second secret to keep in sync would be
// one secret too many.
func transportConfig(t config.Transport, token string) *transport.Config {
	return &transport.Config{
		Type:        t.Type,
		Listen:      t.Listen,
		ServerName:  t.ServerName,
		Dest:        t.Dest,
		PrivateKey:  t.PrivateKey,
		PublicKey:   t.PublicKey,
		ShortID:     t.ShortID,
		Fingerprint: t.Fingerprint,
		UUID:        config.UUIDFromToken(token),

		CertificateFile:      t.CertificateFile,
		KeyFile:              t.KeyFile,
		PinnedPeerCertSha256: t.PinnedPeerCertSha256,
		Path:                 t.Path,
		XHTTPMode:            t.XHTTPMode,

		XHTTPMaxPostBytes:      t.XHTTPMaxPostBytes,
		XHTTPMinPostIntervalMS: t.XHTTPMinPostIntervalMS,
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

	// The embedded transport carries the channels to the relay. The bridge
	// keeps speaking SOCKS5 to itself, so it only has to be pointed at the
	// transport's own listener instead of an externally installed Xray.
	if cfg.Transport.Type != "" {
		tcfg := transportConfig(cfg.Transport, cfg.Token)
		// The transport dials the relay where the world can reach it.
		tcfg.Address = cfg.ServerAddr
		tr, err := transport.NewClient(tcfg, cfg.Transport.Target)
		if err != nil {
			fail("client: %v", err)
		}
		defer tr.Close()
		cfg.Socks5 = tr.Addr()
		// Inside the tunnel the bridge asks for the relay's channel
		// listener, not for the public address of the relay.
		cfg.TunnelTarget = cfg.Transport.Target
		log.Info("transport ready", "relay", cfg.ServerAddr, "type", cfg.Transport.Type)
	}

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
