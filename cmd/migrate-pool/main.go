// Command migrate-pool checks and transfers a drained controller offline.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"syscall"

	"github.com/lerenn/paseo-kubepools/internal/controller"
	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

const gatewayUID = 1000

func readExport(path string) (controller.RouteExport, error) {
	var export controller.RouteExport
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return export, errors.New("need a private route export owned by the controller user with mode 0600")
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &export) != nil {
		return export, errors.New("invalid Gateway export")
	}
	canonical, err := json.Marshal(export)
	if err != nil || !bytes.Equal(data, append(canonical, '\n')) {
		return export, errors.New("unexpected Gateway export format")
	}
	return export, nil
}

func main() {
	root := flag.String("sessions", "", "controller step only: mounted controller data directory")
	export := flag.String("route-export", "", "controller step only: private copy of the fresh Gateway export")
	routes := flag.String("routes", "", "Gateway step only: mounted route directory (private export on stdout)")
	approve := flag.String("apply", "", "reviewed Digest for controller or RouteDigest for Gateway")
	gid := flag.Uint("gid", 0, "controller step only: session group ID")
	syncExport := flag.Bool("nfs-sync-export", false, "use only for a verified synchronous NFS export")
	flag.Parse()
	routeStep := *routes != "" && *root == "" && *export == "" && *gid == 0 && !*syncExport
	sessionStep := *routes == "" && *root != "" && *export != "" && *gid > 0 && *gid <= 1<<32-1
	if (!routeStep && !sessionStep) || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	var p controller.TransferPlan
	dec := json.NewDecoder(os.Stdin)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || dec.Decode(new(any)) != io.EOF {
		log.Fatal("invalid controller transfer plan")
	}
	if routeStep {
		snapshot, err := p.TransferRoutes(gateway.RouteStore{Directory: *routes}, gatewayUID, *approve)
		if err != nil {
			log.Fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(snapshot); err != nil {
			log.Fatal(err)
		}
		return
	}
	if os.Geteuid() != sessionstorage.ControllerUID {
		log.Fatal("run the session step as the controller storage user")
	}
	mode := sessionstorage.SyncDirectory
	if *syncExport {
		mode = sessionstorage.SyncNFSExport
	}
	s, err := sessionstorage.Open(*root, sessionstorage.ControllerUID, uint32(*gid), mode)
	if err != nil {
		log.Fatal(err)
	}
	report, err := p.Transfer(s, func() (controller.RouteExport, error) { return readExport(*export) }, *approve)
	if err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(report); err != nil {
		log.Fatal(err)
	}
	if *approve != "" {
		if report.AwaitingRoutes {
			fmt.Fprintln(os.Stderr, "Interlocked. Apply RouteDigest as the Gateway user and repeat with fresh readback.")
		} else {
			fmt.Fprintln(os.Stderr, "Transfer committed. Verify the destination before starting any writer.")
		}
	}
}
