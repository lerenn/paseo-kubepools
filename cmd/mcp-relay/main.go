package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/relay"
)

func main() {
	upstream, err := relay.ParseUpstream(os.Getenv("MCP_RELAY_UPSTREAM"))
	if err != nil {
		log.Fatal("Invalid MCP relay configuration.")
	}
	loadCA := func() ([]byte, error) { return os.ReadFile(relay.CAFile) }
	ca, err := loadCA()
	if err != nil {
		log.Fatal("Invalid MCP relay configuration.")
	}
	if _, err := relay.TrustRoots(ca); err != nil {
		log.Fatal("Invalid MCP relay configuration.")
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "--probe" {
			log.Fatal("Invalid MCP relay argument.")
		}
		if err := relay.Probe(context.Background(), relay.Address); err != nil {
			os.Exit(1)
		}
		return
	}
	server := &http.Server{Addr: relay.Address, Handler: relay.New(upstream, loadCA), ReadHeaderTimeout: 10 * time.Second}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("MCP relay could not listen.")
	}
}
