// Command migrate-pool checks and transfers a drained controller offline.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/lerenn/paseo-kubepools/internal/controller"
	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
	"io"
	"log"
	"os"
)

func main() {
	root := flag.String("sessions", "", "mounted controller data directory")
	routes := flag.String("routes", "", "mounted Gateway route directory")
	approve := flag.String("apply", "", "digest from a checked dry run")
	gid := flag.Uint("gid", 0, "session group ID")
	syncExport := flag.Bool("nfs-sync-export", false, "use only for a verified synchronous NFS export")
	flag.Parse()
	if *root == "" || *routes == "" || *gid == 0 || *gid > 1<<32-1 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	var p controller.TransferPlan
	dec := json.NewDecoder(os.Stdin)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || dec.Decode(new(any)) != io.EOF {
		log.Fatal("invalid controller transfer plan")
	}
	mode := sessionstorage.SyncDirectory
	if *syncExport {
		mode = sessionstorage.SyncNFSExport
	}
	s, err := sessionstorage.Open(*root, sessionstorage.ControllerUID, uint32(*gid), mode)
	if err != nil {
		log.Fatal(err)
	}
	report, err := p.Transfer(s, gateway.RouteStore{Directory: *routes}, *approve)
	if err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(report); err != nil {
		log.Fatal(err)
	}
	if *approve != "" {
		fmt.Fprintln(os.Stderr, "Transfer committed. Verify the destination before starting any writer.")
	}
}
