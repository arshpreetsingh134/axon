package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"axon/internal/descriptor"
)

// fakePython writes a python that only knows its version and how to say its name.
func fakePython(t *testing.T, dir, name, version string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *version_info*) echo %s ;; *) echo ran-%s ;; esac\n", version, version)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func hookPython(t *testing.T, env []string) string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "python3 script.py")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestHookPath(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	fakePython(t, bin, "python3", "3.9")

	if env, err := hookPath(""); err != nil || env != nil {
		t.Fatalf("no minimum: %v %v", env, err)
	}
	if env, err := hookPath("3.9"); err != nil || env != nil {
		t.Fatalf("the python3 on PATH is new enough: %v %v", env, err)
	}
	if _, err := hookPath("3.11"); err == nil || !strings.Contains(err.Error(), "3.11 or newer") {
		t.Fatalf("no newer Python: %v", err)
	}
	if _, err := hookPath("three"); err == nil || !strings.Contains(err.Error(), "not a Python 3 version") {
		t.Fatalf("not a version: %v", err)
	}
	fakePython(t, bin, "python3.12", "3.12")
	env, err := hookPath("3.11")
	if err != nil {
		t.Fatal(err)
	}
	if got := hookPython(t, env); got != "ran-3.12" {
		t.Fatalf("the hook ran %q", got)
	}
}

func TestHookPathAsksUV(t *testing.T) {
	bin, elsewhere := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	fakePython(t, bin, "python3", "3.9")
	fakePython(t, elsewhere, "it's python", "3.13")
	uv := fmt.Sprintf("#!/bin/sh\n[ \"$1 $2\" = 'python find' ] && echo \"%s\"\n", filepath.Join(elsewhere, "it's python"))
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	env, err := hookPath("3.11")
	if err != nil {
		t.Fatal(err)
	}
	if got := hookPython(t, env); got != "ran-3.13" {
		t.Fatalf("the hook ran %q", got)
	}
}

// A hook stage runs its commands with the stage's variables; a dry run runs none, and needs no Python.
func TestRunStagePostApply(t *testing.T) {
	dir := t.TempDir()
	m := &descriptor.Model{Dir: dir, C: &descriptor.Cluster{Name: "demo", Hooks: descriptor.Hooks{
		PostApply: []string{`echo "$AXON_STAGE $AXON_NAMESPACE" > ran`}, Python: "3.99"}}}
	v := HookVars{Env: "dev", Target: "k8s", Namespace: "demo-dev"}
	if err := RunStage(m, v, "post_apply", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("a dry run ran the hook")
	}
	m.C.Hooks.Python = ""
	if err := RunStage(m, v, "post_apply", false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ran")); strings.TrimSpace(string(b)) != "post_apply demo-dev" {
		t.Fatalf("the hook wrote %q", b)
	}
}
