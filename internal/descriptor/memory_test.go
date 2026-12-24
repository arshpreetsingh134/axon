package descriptor

import (
	"strings"
	"testing"
)

func TestMemoryError(t *testing.T) {
	c := &Cluster{Apps: []App{{Name: "shop.app"}}}
	for _, tc := range []struct{ app, size, want string }{
		{"shop.app", "1Gi", ""},
		{"shop.app", "512Mi", ""},
		{"shop.app", "1 GB", "not a memory size"},
		{"shop.app", "0", "not a memory size"},
		{"shop.ap", "1Gi", "not an [[app]]"},
	} {
		c.Deploy.Memory = map[string]string{tc.app: tc.size}
		err := c.MemoryError()
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s = %q: %v, want %q", tc.app, tc.size, err, tc.want)
		}
	}
}

func TestOverlayMergesMemoryAndHooks(t *testing.T) {
	d := DeployDefaults{Memory: map[string]string{"a": "1Gi", "b": "1Gi"}}
	mergeDeploy(&d, DeployDefaults{Memory: map[string]string{"b": "2Gi"}})
	if d.Memory["a"] != "1Gi" || d.Memory["b"] != "2Gi" {
		t.Errorf("memory %v", d.Memory)
	}
	h := Hooks{Python: "3.11", PostApply: []string{"x"}}.Merge(Hooks{PostApply: []string{"y"}})
	if h.Python != "3.11" || strings.Join(h.Stage("post_apply"), ",") != "x,y" {
		t.Errorf("hooks %+v", h)
	}
	if h = h.Merge(Hooks{Python: "3.12"}); h.Python != "3.12" {
		t.Errorf("python %q", h.Python)
	}
}
