package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/lerenn/paseo-kubepools/internal/poolconfig"
	"log"
	"os"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/retirefenced"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

func main() {
	var options retirefenced.Options
	flag.StringVar(&options.Pod, "pod", "", "Workspace Pod name")
	flag.StringVar(&options.UID, "uid", "", "Exact workspace Pod UID")
	flag.BoolVar(&options.DryRun, "dry-run", false, "Report the recovery steps without writing")
	flag.BoolVar(&options.Confirmed, "confirm-writer-stopped", false, "The writer process is no longer present on its node")
	flag.Parse()
	if flag.NArg() != 0 || options.Pod == "" || options.UID == "" {
		flag.Usage()
		os.Exit(1)
	}
	if !options.DryRun && !options.Confirmed {
		log.Fatal("Pass --confirm-writer-stopped only after verifying that no workspace writer remains on the node.")
	}
	options.Service, options.Output = os.Getenv("CONTROLLER_SERVICE"), os.Stdout
	if err := run(options); err != nil {
		log.Fatal(err)
	}
}

func run(options retirefenced.Options) error {
	raw, err := os.ReadFile(os.Getenv("CONTROLLER_CONFIG"))
	if err != nil {
		return err
	}
	var config struct {
		Pools map[string]struct {
			SessionPersistence struct {
				GID *uint32 `json:"gid"`
			} `json:"sessionPersistence"`
		} `json:"pools"`
	}
	raw, err = poolconfig.Normalize(raw, false)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return err
	}
	var gid *uint32
	for _, pool := range config.Pools {
		value := pool.SessionPersistence.GID
		if value == nil || (gid != nil && *gid != *value) {
			return fmt.Errorf("controller pools do not agree on the session GID")
		}
		gid = value
	}
	if gid == nil {
		return fmt.Errorf("controller configuration has no session storage pools")
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	mode, err := sessionstorage.MountSyncMode(string(mountinfo), sessionstorage.Root, os.Getenv("SESSION_STORAGE_NFS_SYNC_EXPORT") == "true")
	if err != nil {
		return err
	}
	store, err := sessionstorage.Open(sessionstorage.Root, sessionstorage.ControllerUID, *gid, mode)
	if err != nil {
		return err
	}
	client, err := leadership.InCluster(os.Getenv("SANDBOX_NAMESPACE"))
	if err != nil {
		return err
	}
	return retirefenced.Run(context.Background(), client, store, options)
}
