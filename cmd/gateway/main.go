package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lerenn/paseo-kubepools/internal/poolconfig"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func main() {
	signals, unsubscribe := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer unsubscribe()
	if err := run(signals); err != nil {
		log.Fatal(err)
	}
}

func run(signals context.Context) error {
	grace, err := drainGrace(os.Getenv("GATEWAY_DRAIN_GRACE_MS"))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(os.Getenv("GATEWAY_CONFIG"))
	if err != nil {
		return err
	}
	var config gateway.Config
	raw, err = poolconfig.Normalize(raw, true)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return err
	}
	policy, err := gateway.NewPolicy(config)
	if err != nil {
		return err
	}
	state := gateway.RouteStore{Directory: os.Getenv("GATEWAY_STATE")}
	if err := state.Check(); err != nil {
		return err
	}
	const credentials = "/credentials"
	if err := gateway.ValidateUpstream(config, credentials); err != nil {
		return err
	}

	logError := func(err error) { log.Printf("Gateway: %v", err) }
	process, cancel := context.WithCancel(context.Background())
	defer cancel()
	var runtime *leadership.Runtime
	var leader gateway.MutationLeader
	if os.Getenv("GATEWAY_LEADERSHIP_ENABLED") == "true" {
		client, err := leadership.InCluster(os.Getenv("POD_NAMESPACE"))
		if err != nil {
			return err
		}
		runtime, err = leadership.New(leadership.Config{Client: client,
			LeaseName: os.Getenv("GATEWAY_LEASE_NAME"), PodName: os.Getenv("POD_NAME"), PodUID: os.Getenv("POD_UID"),
			PrepareToLead: state.Check, LogError: logError})
		if err != nil {
			return err
		}
		leader = runtime
	}
	handler := gateway.NewGateway(policy, state, gateway.Upstream{CredentialsDirectory: credentials}, leader)
	server, err := gateway.NewServer(":8443", handler, "/tls")
	if err != nil {
		return err
	}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(process, logError) }()
	if runtime != nil {
		go runtime.Run(process)
	}
	select {
	case err := <-serverErr:
		if runtime != nil {
			<-runtime.Stop()
		}
		return err
	case <-signals.Done():
		handler.BeginDrain()
		deadline, done := context.WithTimeout(context.Background(), grace)
		defer done()
		if runtime == nil {
			return server.Drain(deadline)
		}
		stopped := runtime.Stop()
		err := server.Drain(deadline)
		// The stream deadline bounds socket shutdown. A writer must yield the
		// Lease before exit, or let Kubernetes fence it by terminating the Pod.
		<-stopped
		return err
	}
}

func drainGrace(value string) (time.Duration, error) {
	if value == "" {
		return 30 * time.Second, nil
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms < 0 || ms > 3_540_000 {
		return 0, fmt.Errorf("drain grace must be an integer between 0 and 3540000 milliseconds")
	}
	return time.Duration(ms) * time.Millisecond, nil
}
