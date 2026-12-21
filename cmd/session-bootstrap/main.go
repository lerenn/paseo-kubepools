package main

import (
	"log"
	"os"
	"regexp"
	"strconv"

	"github.com/lerenn/paseo-kubepools/internal/sessionbootstrap"
)

func main() {
	if len(os.Args) != 2 || !regexp.MustCompile(`^[0-9]+$`).MatchString(os.Args[1]) {
		log.Fatal("Pass a numeric session GID.")
	}
	gid, err := strconv.ParseUint(os.Args[1], 10, 32)
	if err != nil || gid == 1<<32-1 {
		log.Fatal("Pass a valid session GID.")
	}
	if err := sessionbootstrap.Prepare("/claim", sessionbootstrap.ControllerUID, int(gid)); err != nil {
		log.Fatal(err)
	}
	log.Print("Session storage data/ is ready.")
}
