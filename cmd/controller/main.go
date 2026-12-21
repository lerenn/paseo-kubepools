package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/lerenn/paseo-kubepools/internal/controller"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := controller.Run(ctx, func(err error) { log.Print(err) }); err != nil {
		log.Fatal(err)
	}
}
