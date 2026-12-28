package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"screenlog-client/internal/config"
	clmcp "screenlog-client/internal/mcp"
	"screenlog-client/internal/webui"
)

const version = "0.1.0-skeleton"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "version":
		fmt.Println("screenlog-client", version)
	case "config":
		cfg := config.DefaultConfig()
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(cfg)
	case "mcp-stdio":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := clmcp.RunStdio(ctx, nil); err != nil {
			log.Fatalf("mcp-stdio failed: %v", err)
		}
	case "serve-stub":
		fs := flag.NewFlagSet("serve-stub", flag.ExitOnError)
		cfg := config.DefaultConfig()
		addr := fs.String("addr", cfg.WebUIAddr, "loopback listen address")
		_ = fs.Parse(os.Args[2:])
		mux := http.NewServeMux()
		mux.Handle("/mcp", clmcp.NewLoopbackHTTPHandler(nil))
		mux.Handle("/", webui.NewHandler())
		srv := &http.Server{
			Addr:              *addr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		log.Printf("screenlog-client skeleton listening on http://%s (MCP at /mcp)", *addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	default:
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Println("Usage: screenlog-client <version|config|mcp-stdio|serve-stub>")
}
