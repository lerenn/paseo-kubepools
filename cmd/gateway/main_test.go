package main

import (
	"strings"
	"testing"
)

func TestGatewayRequiresLeadership(t *testing.T) {
	for _, enabled := range []string{"", "false", "invalid"} {
		t.Setenv("GATEWAY_LEADERSHIP_ENABLED", enabled)
		if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "Lease leadership") {
			t.Fatalf("unexpected startup result %v", err)
		}
	}
}
