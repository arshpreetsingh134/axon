package commands

import (
	"testing"

	"axon/internal/descriptor"
)

// [images] swaps a pinned member image in a dev deploy (e.g. a newer IAM release candidate); other images stay as pinned.
func TestSubstImagesSwapsPinnedMemberImages(t *testing.T) {
	m := &descriptor.Model{ImageMap: map[string]string{"reg/iam:rc.28@sha256:a": "reg/iam:rc.31@sha256:b"}}
	images := map[string]string{"insurance.safepoint.iam": "reg/iam:rc.28@sha256:a", "shop.app": "reg/shop@sha256:c"}
	substImages(m, images)
	if images["insurance.safepoint.iam"] != "reg/iam:rc.31@sha256:b" || images["shop.app"] != "reg/shop@sha256:c" {
		t.Fatalf("images %v", images)
	}
}

// [[local_build]] arg_commands: a build arg's value is a command's output, run in the cluster directory.
func TestRunArgCommands(t *testing.T) {
	dir := t.TempDir()
	b := localBuild{Args: map[string]string{"TOKEN": "shop"}, ArgCmds: map[string]string{"MODULE_ROLES": `printf '["a","b"]\n'`, "HERE": "pwd -P"}, Dir: dir}
	if err := runArgCommands(&b); err != nil {
		t.Fatal(err)
	}
	if b.Args["MODULE_ROLES"] != `["a","b"]` || b.Args["TOKEN"] != "shop" || b.Args["HERE"] == "" {
		t.Fatalf("args %v", b.Args)
	}
	b.ArgCmds = map[string]string{"X": "exit 3"}
	if err := runArgCommands(&b); err == nil {
		t.Fatal("a failing command must fail the build")
	}
}
