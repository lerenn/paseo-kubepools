//go:build linux

package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

func main() {
	path := os.Getenv("PARKING_AUTHORITY_CONFIG")
	if len(os.Args) != 2 || os.Args[1] != "--serve" || !filepath.IsAbs(path) {
		log.Fatal("parking authority requires --serve and an absolute PARKING_AUTHORITY_CONFIG path")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := parkingauthority.Run(ctx, path); err != nil {
		log.Fatal("parking authority failed")
	}
}
