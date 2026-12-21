package controller

import (
	"context"
	"io"
	"strconv"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
)

// sendFirecrackerDisk is called with the worker pod selected by its Job UID.
// The command and target container are fixed. The request supplies disk data,
// never Kubernetes exec arguments.
func sendFirecrackerDisk(ctx context.Context, open execstream.Opener, workerPod, guest string, size int64, disk io.ReadCloser) error {
	return execstream.SendInput(ctx, open, execstream.PodCommand{
		Pod:       workerPod,
		Container: "firecracker",
		Args: []string{
			"/usr/local/bin/paseo-firecracker", "receive-disk", guest, strconv.FormatInt(size, 10),
		},
	}, disk)
}
