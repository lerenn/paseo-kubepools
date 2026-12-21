package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/controller"
	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

func TestSeparatePrivateRouteExport(t *testing.T) {
	if gatewayUID != 1000 || sessionstorage.ControllerUID != 10001 {
		t.Fatal("storage UID mismatch with chart")
	}
	path := filepath.Join(t.TempDir(), "export.json")
	data, err := json.Marshal(controller.RouteExport{Records: map[string]gateway.Record{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readExport(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if _, err := readExport(path + ".link"); err == nil {
		t.Fatal("linked export accepted")
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := readExport(path); err == nil {
		t.Fatal("shared group access accepted")
	}
}
