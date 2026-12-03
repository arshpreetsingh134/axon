package commands

import (
	"os"
	"testing"

	"axon/internal/descriptor"
	"axon/internal/layout"
	"axon/internal/official"
	"axon/internal/sh"
)

// TestLocalHelixLive lays a local Helix from nothing in throwaway namespaces when HELIX_LIVE_CLUSTER names a cluster directory
// (HELIX_LIVE_CONTEXT, default orbstack). It creates <ns> and <ns>-app and the database <db>; it does not remove them.
func TestLocalHelixLive(t *testing.T) {
	dir := os.Getenv("HELIX_LIVE_CLUSTER")
	if dir == "" {
		t.Skip("HELIX_LIVE_CLUSTER not set")
	}
	ctx := or(os.Getenv("HELIX_LIVE_CONTEXT"), "orbstack")
	f, err := layout.FindCluster(dir, layout.ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	m, err := descriptor.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	m.Overlay.Helix = descriptor.HelixConfig{Namespace: "helix-live-test", Database: "helix_live_test"}
	desc, err := official.LoadDescriptor(m.Found.Path)
	if err != nil {
		t.Fatal(err)
	}
	app := "helix-live-test-app"
	_, _ = sh.Output("kubectl", "--context", ctx, "create", "namespace", app)
	for i := 0; i < 2; i++ { // the second run must change nothing
		h, err := ensureLocalHelix(m, desc, "dev", ctx, app, false)
		if err != nil {
			t.Fatal(err)
		}
		if h == nil {
			t.Fatal("no local Helix planned")
		}
		if out, code := h.engine(ctx, "entities", "readiness"); code != 0 {
			t.Fatalf("not ready (%d): %s", code, out)
		}
	}
	if typ, _ := sh.Output("kubectl", "--context", ctx, "-n", app, "get", "service", "helix", "-o", "jsonpath={.spec.type}/{.spec.externalName}"); typ != "ExternalName/helix.helix-live-test.svc.cluster.local" {
		t.Fatalf("Service helix: %s", typ)
	}
}
