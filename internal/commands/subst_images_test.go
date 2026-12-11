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
