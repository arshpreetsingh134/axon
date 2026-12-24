package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"axon/internal/cli"
	"axon/internal/descriptor"
	"axon/internal/envcfg"
	"axon/internal/official"
	"axon/internal/release"
	"axon/internal/sh"
	"axon/internal/ui"
)

// runOfficialPlan is `env plan <env> [<release>]` for an official environment
// (plan T1.1/T1.3): render the deploy objects axon knows how to render, read
// the live objects' last-applied configuration with the developer's own kube
// context, and show what a deploy would change. It changes nothing.
func runOfficialPlan(c *cli.Ctx, m *descriptor.Model, l *official.Layout, e *envcfg.Env, env string) error {
	ctx := or(or(c.String("context"), e.Context), m.C.Deploy.Context)
	offline := c.Bool("offline")
	if !offline && ctx == "" {
		return cli.Usage("env plan: pass --context <your kube context for the cluster>, or --offline to only render")
	}
	r, err := renderOfficial(m, l, e, env, c.Arg(1), ctx, offline, nil)
	if err != nil {
		return err
	}
	objs, skipped, version := r.objs, r.skipped, r.version
	if out := c.String("out"); out != "" {
		for _, o := range objs {
			k := strings.Split(official.Key(o), "/")
			dir := filepath.Join(out, k[0])
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(official.Normalize(o), "", " ")
			if err := os.WriteFile(filepath.Join(dir, k[1]+".json"), append(b, '\n'), 0o644); err != nil {
				return err
			}
		}
		ui.OK("wrote %d rendered object(s) to %s", len(objs), out)
	}
	if offline {
		ui.OK("rendered %d object(s) for release %s (offline: not compared with the cluster)", len(objs), version)
		for _, s := range skipped {
			ui.Sub("not rendered yet: %s", s)
		}
		return nil
	}

	kinds := map[string]bool{}
	for _, o := range objs {
		kinds[strings.ToLower(fmt.Sprint(o["kind"]))] = true
	}
	var kl []string
	for k := range kinds {
		kl = append(kl, k)
	}
	sort.Strings(kl)
	live, _, err := official.FetchLive(ctx, e.Namespace, kl)
	if err != nil {
		return err
	}
	plan := official.Plan(objs, live)
	if c.Bool("json") {
		return ui.JSON(map[string]any{"release": version, "plan": plan, "notRendered": skipped})
	}
	n := map[string]int{}
	for _, p := range plan {
		n[p.Action]++
		switch p.Action {
		case "create":
			ui.Out("  %s %s", ui.Green("+"), p.Key)
		case "change":
			ui.Out("  %s %s", ui.Yellow("~"), p.Key)
			max := 6
			if c.Bool("verbose") {
				max = len(p.Diffs)
			}
			for i, d := range p.Diffs {
				if i == max {
					ui.Out("      … %d more (--verbose)", len(p.Diffs)-max)
					break
				}
				ui.Out("      %s", d)
			}
		}
	}
	ui.OK("release %s on %s: %d unchanged, %d to change, %d to create (of %d rendered objects)", version, env, n["unchanged"], n["change"], n["create"], len(objs))
	ui.Note("not rendered yet: the IAM schema ConfigMap (shipped inside the IAM image) and the secrets fingerprint (needs secret values)")
	for _, s := range skipped {
		ui.Sub("not rendered yet: %s", s)
	}
	return nil
}

// liveIAMInputs reads the IAM Deployment's runtime inputs from the cluster:
// the first administrator's subject (from the live Deployment) and the IAM
// configuration's hash (from the live ConfigMap).
func liveIAMInputs(ctx, ns string, desc *official.Descriptor) (subject, hash string) {
	for _, a := range desc.App {
		if a.Kind != "iam" {
			continue
		}
		la := `jsonpath={.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}`
		if out, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "deployment", official.K8sName(a.Name), "-o", la); err == nil && out != "" {
			var d official.Object
			if json.Unmarshal([]byte(out), &d) == nil {
				t, _ := d["spec"].(map[string]any)["template"].(map[string]any)
				if md, ok := t["metadata"].(map[string]any); ok {
					if an, ok := md["annotations"].(map[string]any); ok {
						subject, _ = an["mycel.dev/first-admin-subject"].(string)
					}
				}
			}
		}
		if out, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "configmap", "mycel-iam-configuration", "-o",
			`jsonpath={.metadata.annotations.mycel\.dev/iam-configuration}`); err == nil {
			hash = out
		}
	}
	return subject, hash
}

// rendered is what renderOfficial produced.
type rendered struct {
	objs      []official.Object
	skipped   []string
	version   string
	dev       bool
	iamOrigin string            // the cluster IAM's front-door URL (dev)
	origins   map[string]string // each hosted app's front-door URL (dev)
	keycloak  string            // the identity provider's front-door URL (dev)
}

// renderOfficial renders the deploy objects of an environment of a
// pipeline-released cluster. An official environment renders from a release
// record; a dev environment (the developer profile) renders the members'
// pinned images (github/materializations) with plain HTTP on the front door,
// the local Docker Postgres and the environment's overrides, and leaves the
// running fabric, databases and NetworkPolicies to the cluster.
// local maps image-backed members to images built from the developer's checkouts (dev only; see up --build), keys
// mounts workflow clients' private keys (dev only; SPEC.md Appendix C.13).
func renderOfficial(m *descriptor.Model, l *official.Layout, e *envcfg.Env, env, release, ctx string, offline bool, local map[string]string,
	keys ...map[string]official.ServiceKey) (*rendered, error) {
	dev := e.Tier == "dev"
	desc, err := official.LoadDescriptor(m.Found.Path)
	if err != nil {
		return nil, err
	}
	titles, tokens, err := l.MemberMeta()
	if err != nil {
		return nil, err
	}
	in := &official.RenderInput{Namespace: e.Namespace, Domain: e.Domain, IngressClass: or(e.IngressClass, "traefik"), Desc: desc, Titles: titles, Tokens: tokens}
	version := or(release, e.Release)
	tables := map[string]map[string]string{}
	traefikSvc := "traefik-internal"
	if dev {
		version = "local"
		in.Images = l.PinnedImages()
		for k, v := range l.WorkerImages() {
			in.Images[k] = v
		}
		for k, v := range local {
			in.Images[k] = v
		}
		if len(keys) > 0 {
			in.ServiceKeys = keys[0]
		}
		in.Scheme, in.PGDocker, in.ImageIDs = "http", true, true
		in.RegisterHostedApps = true
		in.FrontPort = fabricInt(desc, "traefik", "http")
		in.PG = official.PG{Host: "host.docker.internal", Port: fabricInt(desc, "postgres", "port"), User: "mycel"}
		if ov, err := envcfg.LoadOverrides(m.Dir, env); err == nil {
			in.AppEnv = ov.AppEnv
		}
		traefikSvc = "traefik"
		in.Entrypoints, in.NoPullSecret = "web", true
		substImages(m, in.Images)
		if !offline {
			devRuntime(ctx, e.Namespace, in, desc, latestReleaseModules(m))
			substImages(m, in.Images)
			// the catalogs of every member, the platform apps' included, once devRuntime has chosen their images
			in.Catalogs = imageCatalogs(in.Images)
			// the hosts' public proof keys, from the proof-key Secrets (a deploy has created any that were missing)
			if hk, err := ensureHostKeys(desc, ctx, e.Namespace, true); err == nil {
				in.HostKeys = hk
			}
		}
	} else {
		rec, err := loadRelease(m, version)
		if err != nil {
			return nil, err
		}
		pg, err := official.LoadPG(m.Dir, env)
		if err != nil {
			return nil, fmt.Errorf("platforms/%s.outputs.json: %w", env, err)
		}
		in.PG, in.Images = pg, rec.Table("modules")
		for _, t := range []string{"fabric", "products", "knowledge_base", "modules"} {
			tables[t] = rec.Table(t)
		}
	}
	// Apps left out of this environment: [deploy].skip (axon.toml) and exclude_apps (environments/<env>.toml). Neither is rendered or
	// registered in the IAM configuration (a left-out app still registered there claims its permissions, and an IAM refuses two apps
	// declaring the same permission). Their live objects are left as they are.
	if in.Exclude == nil {
		in.Exclude = map[string]string{}
	}
	for _, name := range m.Skipped {
		in.Exclude[name] = "left out by [deploy].skip"
	}
	for _, name := range e.ExcludeApps {
		in.Exclude[name] = "excluded by environments/" + env + ".toml"
	}
	if !offline {
		ip, err := sh.Output("kubectl", "--context", ctx, "-n", e.Namespace, "get", "service", traefikSvc, "-o", "jsonpath={.spec.clusterIP}")
		if err != nil {
			return nil, fmt.Errorf("read the %s service IP: %w", traefikSvc, err)
		}
		in.TraefikIP = ip
	}
	in.ClusterName = m.C.Name
	if !offline {
		in.IAMFirstAdminSubject, in.IAMConfigHash = liveIAMInputs(ctx, e.Namespace, desc)
		if dev && in.IAMFirstAdminSubject == "" {
			// a first deploy: the first administrator is the identity provider's user admin@<cluster>.com
			sub, err := firstAdminSubject(m, desc, in, env, ctx)
			if err != nil {
				ui.Warn("the first IAM administrator: %v", err)
			}
			in.IAMFirstAdminSubject = sub
		}
	}
	// The IAM configuration comes first: the IAM Deployment carries its hash.
	var iamObjs []official.Object
	var iamSkipped []string
	if kc, ok := desc.Fabric["keycloak"].(map[string]any); ok {
		var liveIAM official.Object
		if !offline {
			if out, err := sh.Output("kubectl", "--context", ctx, "-n", e.Namespace, "get", "configmap", "mycel-iam-configuration",
				"-o", `jsonpath={.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}`); err == nil && out != "" {
				_ = json.Unmarshal([]byte(out), &liveIAM)
			}
		}
		realm, _ := kc["realm"].(string)
		client, _ := kc["client"].(string)
		iam, unknown := official.RenderIAMConfig(in, official.LoadDemoPeople(m.Dir), realm, client, official.LiveIAMRuntime(liveIAM))
		iamObjs = append(iamObjs, iam)
		for _, u := range unknown {
			iamSkipped = append(iamSkipped, "IAM configuration: "+u)
		}
		if in.IAMConfigHash == "" && dev {
			md, _ := iam["metadata"].(map[string]any)
			ann, _ := md["annotations"].(map[string]any)
			in.IAMConfigHash, _ = ann["mycel.dev/iam-configuration"].(string)
		}
	}
	objs, shadow, skipped := official.RenderAppCore(in)
	workers, wskipped := official.RenderWorkers(in)
	objs, skipped = append(objs, workers...), append(skipped, wskipped...)
	if dev { // [deploy.memory] (axon.toml) is the developer's; an official environment runs what its pipeline renders
		if err := m.C.MemoryError(); err != nil {
			return nil, err
		}
		official.SetMemory(objs, m.C.Deploy.Memory)
	}
	if !dev {
		fabric, fskipped := official.RenderFabric(in, official.LoadFabricVars(m.Dir, env, tables))
		objs, skipped = append(objs, fabric...), append(skipped, fskipped...)
		objs = append(objs, official.RenderDatabases(in))
	}
	objs, skipped = append(objs, iamObjs...), append(skipped, iamSkipped...)
	if !dev { // a developer's namespace carries no NetworkPolicies
		objs = append(objs, official.RenderNetworkPolicies(in, append(append([]official.Object{}, objs...), shadow...), official.LoadFrontendIP(m.Dir, env))...)
		objs = append(objs, official.RenderSingletons(in, official.LoadHelixVaultURL(m.Dir, env))...)
	}
	iamOrigin := ""
	origins := map[string]string{}
	for _, a := range desc.App {
		if a.Host == "" {
			continue
		}
		origins[a.Name] = in.URL(a.Host)
		if a.Kind == "iam" {
			iamOrigin = in.URL(a.Host)
		}
	}
	return &rendered{objs: objs, skipped: skipped, version: version, dev: dev, iamOrigin: iamOrigin, origins: origins,
		keycloak: in.URL("keycloak")}, nil
}

// fabricInt reads [fabric.<name>] <key> as an int (0 when absent).
// substImages applies the [images] substitutions to the members' images of a dev deploy, as they already apply to its
// fabric and core images: a pinned image can be swapped locally (e.g. a newer IAM release candidate) without a pin change.
func substImages(m *descriptor.Model, images map[string]string) {
	for k, v := range images {
		if s := m.SubstImage(v); s != v {
			ui.Sub("%s: %s (substituted under [images])", k, s)
			images[k] = s
		}
	}
}

func fabricInt(d *official.Descriptor, name, key string) int {
	if t, ok := d.Fabric[name].(map[string]any); ok {
		switch v := t[key].(type) {
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
	}
	return 0
}

// devRuntime fills a developer deploy's runtime inputs from the cluster: the
// platform apps' images (they are pinned by the reference tool, not the
// repository), and the members left as they are because their proof-key
// secret does not exist yet (only its existence is checked, never its value).
func devRuntime(ctx, ns string, in *official.RenderInput, desc *official.Descriptor, released map[string]string) {
	in.Exclude = map[string]string{}
	apps := map[string]bool{}
	for _, a := range desc.App {
		apps[a.Name] = true
	}
	for _, s := range desc.Switcher.App {
		apps[s.App] = true
	}
	left := map[string]bool{} // projects with a member left as it is
	for name := range apps {
		N := official.K8sName(name)
		if in.Images[name] == "" {
			if img, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "deployment", N, "-o", "jsonpath={.spec.template.spec.containers[0].image}"); err == nil && img != "" {
				in.Images[name] = img
			}
		}
		if in.Images[name] == "" { // not running yet (a fresh namespace): the image the descriptor pins for the product
			in.Images[name] = productImage(desc, name)
		}
		if in.Images[name] == "" { // nor a product (the platform apps): the image the latest release runs
			in.Images[name] = released[name]
		}
		isProject := false
		for _, a := range desc.App {
			if a.Name == name && a.Kind == "project" {
				isProject = true
			}
		}
		if isProject {
			continue
		}
		if _, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "secret", "mycel-host-"+strings.TrimPrefix(N, "app-"), "-o", "name"); err != nil {
			in.Exclude[name] = "no proof-key secret yet; a deploy creates it"
			left[projectOf(name)] = true
		}
	}
	in.ConsoleModules = map[string][]string{}
	console := desc.Product["clc"].App
	if top, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "deployment", official.K8sName(console), "-o",
		`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="MYCEL_CONSOLE_TOPOLOGY")].value}`); console != "" && err == nil && top != "" {
		var t struct {
			Apps []struct {
				Name    string   `json:"name"`
				Modules []string `json:"modules"`
			} `json:"apps"`
		}
		if json.Unmarshal([]byte(top), &t) == nil {
			for _, a := range t.Apps {
				in.ConsoleModules[a.Name] = a.Modules
			}
		}
	}
	for _, a := range desc.App {
		if a.Kind == "project" && left[projectOf(a.Name)] {
			in.Exclude[a.Name] = "its project's apps stay on their current layout"
		}
	}
}

// productImage is the image a [product.*] table pins for the app name ("" when none does).
func productImage(desc *official.Descriptor, name string) string {
	for _, p := range desc.Product {
		if p.App == name {
			return p.Image
		}
	}
	return ""
}

// projectOf is the project a member belongs to: its name without the last
// dotted part (<project>.app, <project>.wfc, <project>.<module>).
func projectOf(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[:i]
	}
	return name
}

// latestReleaseModules is the [modules] table of the highest-numbered release record (nil when there is none).
func latestReleaseModules(m *descriptor.Model) map[string]string {
	files, _ := filepath.Glob(filepath.Join(release.Dir(m.Dir), "*.toml"))
	best, bestV := "", []int(nil)
	for _, f := range files {
		v := strings.TrimSuffix(filepath.Base(f), ".toml")
		var parts []int
		ok := true
		for _, p := range strings.Split(v, ".") {
			n, err := strconv.Atoi(p)
			if err != nil {
				ok = false
				break
			}
			parts = append(parts, n)
		}
		if !ok {
			continue
		}
		if bestV == nil || versionLess(bestV, parts) {
			best, bestV = v, parts
		}
	}
	if best == "" {
		return nil
	}
	r, err := loadRelease(m, best)
	if err != nil {
		return nil
	}
	return r.Table("modules")
}

func versionLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// firstAdminSubject is the identity provider's subject of admin@<cluster>.com: the Keycloak user id the IAM bootstraps as its
// first administrator.
func firstAdminSubject(m *descriptor.Model, desc *official.Descriptor, in *official.RenderInput, env, ctx string) (string, error) {
	kc, _ := desc.Fabric["keycloak"].(map[string]any)
	realm, _ := kc["realm"].(string)
	if realm == "" {
		return "", fmt.Errorf("no [fabric.keycloak] realm")
	}
	pw, ok := developerValue(m, env, ctx, "KEYCLOAK_ADMIN_PASSWORD")
	if !ok || pw == "" {
		pw = "admin"
	}
	k, err := keycloakSignIn(in.URL("keycloak"), "admin", pw)
	if err != nil {
		return "", err
	}
	email := "admin@" + m.C.Name + ".com"
	id, err := k.userID(realm, email)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("realm %s has no user %s (the Keycloak provisioning creates it)", realm, email)
	}
	return id, nil
}
