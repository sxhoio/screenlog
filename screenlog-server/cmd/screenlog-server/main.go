package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"screenlog-server/internal/api"
	"screenlog-server/internal/config"
)

const version = "0.1.0-skeleton"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("screenlog-server", version)
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		cfg := config.DefaultConfig()
		addr := fs.String("addr", cfg.ListenAddr, "HTTP listen address (default loopback)")
		_ = fs.Parse(os.Args[2:])
		if cfg.AuthToken == "" {
			log.Printf("WARNING: %s is unset; /v1/* and /mcp will return 503 until configured", cfg.AuthTokenEnv)
		}
		srv := &http.Server{
			Addr:              *addr,
			Handler:           api.NewHandler(api.Options{AuthToken: cfg.AuthToken}),
			ReadHeaderTimeout: 5 * time.Second,
		}
		log.Printf("screenlog-server skeleton listening on http://%s", *addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	default:
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Println("Usage: screenlog-server <version|serve>")
}
