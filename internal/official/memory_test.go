package official

import "testing"

func TestSetMemoryChangesOnlyTheNamedApp(t *testing.T) {
	dep := func(name string) Object {
		return Object{"kind": "Deployment", "metadata": map[string]any{"name": name}, "spec": map[string]any{"template": map[string]any{
			"spec": map[string]any{"containers": []any{map[string]any{"resources": map[string]any{
				"limits": map[string]any{"memory": "256Mi"}, "requests": map[string]any{"memory": "32Mi"}}}}}}}}
	}
	limit := func(o Object, kind string) any {
		c := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
		return c["resources"].(map[string]any)[kind].(map[string]any)["memory"]
	}
	a, b := dep(K8sName("shop.wfc.worker")), dep(K8sName("shop.app"))
	SetMemory([]Object{a, b, {"kind": "Service"}}, map[string]string{"shop.wfc.worker": "1Gi"})
	if limit(a, "limits") != "1Gi" || limit(a, "requests") != "32Mi" || limit(b, "limits") != "256Mi" {
		t.Errorf("limits %v %v, request %v", limit(a, "limits"), limit(b, "limits"), limit(a, "requests"))
	}
}
