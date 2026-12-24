package official

// SetMemory sets the memory limit of each named app's Deployment ([deploy.memory], app name → quantity).
func SetMemory(objs []Object, limits map[string]string) {
	byDeployment := map[string]string{}
	for app, v := range limits {
		byDeployment[K8sName(app)] = v
	}
	for _, o := range objs {
		if o["kind"] != "Deployment" {
			continue
		}
		md, _ := o["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		v, ok := byDeployment[name]
		if !ok {
			continue
		}
		spec, _ := o["spec"].(map[string]any)
		tmpl, _ := spec["template"].(map[string]any)
		pod, _ := tmpl["spec"].(map[string]any)
		cs, _ := pod["containers"].([]any)
		if len(cs) == 0 {
			continue
		}
		c, _ := cs[0].(map[string]any)
		res, _ := c["resources"].(map[string]any)
		if res == nil {
			res = map[string]any{}
			c["resources"] = res
		}
		lim, _ := res["limits"].(map[string]any)
		if lim == nil {
			lim = map[string]any{}
			res["limits"] = lim
		}
		lim["memory"] = v
	}
}
