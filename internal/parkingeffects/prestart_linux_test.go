//go:build linux

package parkingeffects

import (
	"testing"
)

func TestSessionScope(t *testing.T) {
	_, _, i, p := pinFixture()
	i.Stage = "bind"
	p.Stage = "bind"
	ctx, cancel := sessionContext(t.Context(), i, p)
	defer cancel()
	v, ok := HeldSession(ctx, i)
	if !ok || !v.Live() || v.Check() != nil {
		t.Fatal("missing hold")
	}
	other := i
	other.Head = sum("other")
	if _, ok := HeldSession(ctx, other); ok {
		t.Fatal("wrong head")
	}
	cancel()
	if _, ok := HeldSession(ctx, i); ok || v.Check() == nil || v.Live() || v.Limit(1) == nil {
		t.Fatal("retained session")
	}
	if _, e := v.Observe(); e == nil {
		t.Fatal("renewal")
	}
}
