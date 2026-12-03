package commands

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadEnvExampleSections(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env.example")
	_ = os.WriteFile(p, []byte(`# header
# ── Required ────
# the URL
HELIX_URL=http://helix:7373

# may be empty
PULSE_API_KEY=
# ── Generated ──
POSTGRES_PASSWORD=
# ── Optional ──
X=1
`), 0o600)
	es, ok, err := readEnvExample(p)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got := map[string]string{}
	for _, e := range es {
		got[e.Name] = e.Section
	}
	if got["HELIX_URL"] != "Required" || got["PULSE_API_KEY"] != "Required" || got["POSTGRES_PASSWORD"] != "Generated" || got["X"] != "Optional" {
		t.Fatalf("sections %v", got)
	}
	if es[1].Comment[0] != "may be empty" || es[0].Default != "http://helix:7373" {
		t.Fatalf("entry %+v", es[1])
	}
	if _, ok, _ := readEnvExample(filepath.Join(t.TempDir(), "none")); ok {
		t.Fatal("a missing file reads as present")
	}
}
