package commands

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"axon/internal/cli"
	"axon/internal/deploy"
	"axon/internal/descriptor"
	"axon/internal/envcfg"
	"axon/internal/official"
	"axon/internal/sh"
	"axon/internal/ui"
)

// runPipelineDevDeploy is `env deploy dev` / `up` for the dev environment of a
// pipeline-released cluster whose members are image-backed. It deploys exactly
// what `env plan dev` shows: the official renderer's objects for the pinned
// images, with the dev profile (SPEC.md Appendix C.11). It applies only the
// objects the plan creates or changes (kubectl apply, so each keeps the
// last-applied configuration the plan compares with), waits for every rolled
// Deployment, retires the old-layout worker a newly created worker replaces,
// and runs the cluster's post_deploy hooks. The images are the pipeline's pins;
// with --build, the members a [[local_build]] recipe covers are built from the
// developer's checkouts with the pipeline's Dockerfile when the checkout moved
// past its pin or has uncommitted changes (--app names members, --rebuild takes
// every one), and run instead of their pins (SPEC.md Appendix C.12).
func runPipelineDevDeploy(c *cli.Ctx, m *descriptor.Model, l *official.Layout, e *envcfg.Env) error {
	ctx := or(or(c.String("context"), e.Context), m.C.Deploy.Context)
	if ctx == "" {
		return cli.Usage("%s: pass --context <your kube context for the dev cluster>", c.Verb.Name)
	}
	if len(c.Strings("module")) > 0 {
		return cli.Usage("%s: the dev environment of this cluster runs one image per member; --module does not apply (use --build, with --app <member> to build one)", c.Verb.Name)
	}
	if !c.Bool("build") && (len(c.Strings("app")) > 0 || c.Bool("rebuild")) {
		return cli.Usage("%s: --app and --rebuild choose what --build builds; add --build", c.Verb.Name)
	}
	dry := c.Bool("dry-run")
	timeout := 10 * time.Minute
	if t := c.String("timeout"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return cli.Usage("%s: --timeout wants a duration like 10m, got %q", c.Verb.Name, t)
		}
		timeout = d
	}

	// The developer's secrets, checked against the cluster's .env.example before anything changes (SPEC.md Appendix C.18).
	if err := checkEnvExample(m, e.Name, ctx, dry); err != nil {
		return err
	}

	// A namespace with no fabric (a first deploy, or one after `axon down` or a deleted namespace): the classic deploy lays it first
	// (namespace, Postgres and the databases, Traefik, Keycloak, Temporal, tracing, post_fabric hooks), then the official renderer deploys
	// the apps onto it as on every other run. The renderer alone never deploys a dev fabric.
	if missing, err := deploy.FabricMissing(ctx, e.Namespace); err != nil {
		return err
	} else if missing {
		o, err := deployOptions(c, c.Verb.Name, e.Name)
		if err != nil {
			return err
		}
		o.Context, o.Build, o.Rebuild, o.Apps = ctx, false, false, nil
		// the fabric answers on the dev environment's domain, the one the rendered apps use (their IAM issuer, Keycloak
		// URL and Ingress hosts), not the descriptor's default
		if e.Domain != "" {
			m.C.Domain = e.Domain
		}
		s, err := openSession(m, o)
		if err != nil {
			return err
		}
		if err := s.Bootstrap(); err != nil {
			return fmt.Errorf("bootstrap the fabric: %w", err)
		}
		if dry {
			ui.Note("dry run: the apps' plan below assumes the fabric the bootstrap would lay")
		}
	}

	// The front door serves the apps' Ingresses (SPEC.md Appendix C.11): the Traefik a bootstrap lays does not until told to.
	if err := ensureFrontDoor(ctx, e.Namespace, or(e.IngressClass, "traefik"), dry); err != nil {
		return err
	}

	var local map[string]string
	failedBuild := map[string]bool{} // members whose local build was attempted and failed
	if c.Bool("build") {
		lock, err := l.Lock()
		if err != nil {
			return err
		}
		_, tokens, err := l.MemberMeta()
		if err != nil {
			return err
		}
		// the pre_build hooks first (they may link the checkouts into place or write the recipes' Dockerfiles), as the
		// classic deploy and the release run them; a dry run lists them
		pre := deploy.HookVars{Env: e.Name, Target: "k8s", Namespace: e.Namespace, KubeContext: ctx}
		if err := deploy.RunStage(m, pre, "pre_build", dry); err != nil {
			return err
		}
		recipes := localRecipes(m.Overlay.LocalBuild, m.Dir, m.Root, l)
		if len(recipes) == 0 {
			return cli.Usage("%s --build: no build recipe: neither a GitHub build workflow nor a [[local_build]] recipe builds a member (SPEC.md Appendix C.12)", c.Verb.Name)
		}
		builds, notes, err := planLocalBuilds(recipes, l.Workflow.Materializations, lock, tokens, m.Root, m.Dir,
			c.Strings("app"), c.Bool("rebuild"), realGit{})
		if err != nil {
			return err
		}
		for _, n := range notes {
			ui.Sub("%s", n)
		}
		if len(builds) == 0 {
			ui.Note("--build: every checkout is at its pin; nothing to build")
		}
		if dry {
			for _, b := range builds {
				ui.Sub("would build %s (%s) with %s", b.Target, b.Why, l.Rel(b.Dockerfile))
			}
		} else if len(builds) > 0 {
			if local, err = buildLocal(builds, c.Bool("rebuild")); err != nil {
				return err
			}
			for _, b := range builds {
				if _, ok := local[b.Target]; !ok {
					failedBuild[b.Target] = true
				}
			}
		}
	}

	// A member keeps the local build it runs now when its own build failed (a failed build must not put it back on an
	// older pin), and, with --app, when it is not one of the apps (a scoped build must not put the rest of the namespace
	// back on its pins).
	if apps := c.Strings("app"); len(apps) > 0 || len(failedBuild) > 0 {
		kept, notes := keepRunningLocal(local, localImagesByMember(liveLocalImages(ctx, e.Namespace), layoutMembers(l)), apps, failedBuild)
		local = kept
		for _, n := range notes {
			ui.Sub("%s", n)
		}
	}

	// Workflow clients (SPEC.md Appendix C.13): their private key Secrets exist before the render mounts them.
	desc, err := official.LoadDescriptor(m.Found.Path)
	if err != nil {
		return err
	}
	var overrides map[string]map[string]string
	if ov, err := envcfg.LoadOverrides(m.Dir, e.Name); err == nil {
		overrides = ov.AppEnv
	}
	// The local Helix (SPEC.md Appendix C.17): running the pinned bundle before any app that calls it starts.
	helix, err := ensureLocalHelix(m, desc, e.Name, ctx, e.Namespace, dry)
	if err != nil {
		return err
	}
	hookVars := deploy.HookVars{Env: e.Name, Target: "k8s", Namespace: e.Namespace, KubeContext: ctx, Extra: helix.hookVars()}

	// App-core runtime Secrets (SPEC.md Appendix C.16): the hosts' proof keys and the IAM's signing and provider secrets.
	if _, err := ensureHostKeys(desc, ctx, e.Namespace, dry); err != nil {
		return err
	}
	if err := ensureIAMSecrets(m, desc, e.Name, ctx, e.Namespace, dry); err != nil {
		return err
	}
	ids := devIdentities(desc, overrides)
	if _, err := ensureKeySecrets(ids, ctx, e.Namespace, dry); err != nil {
		return err
	}
	clients, clientNotes := serviceClients(desc, overrides)
	for _, n := range clientNotes {
		ui.Sub("%s", n)
	}
	if err := ensureClientKeys(clients, ctx, e.Namespace, dry); err != nil {
		return err
	}
	// The cluster IAM's first administrator (SPEC.md Appendix C.19): only the reference tool's deploy makes one, once.
	if ran, err := ensureFirstAdministrator(m, l, desc, e.Name, ctx, e.Namespace, dry); err != nil {
		return err
	} else if ran && helix != nil {
		if err := helix.point(ctx, e.Namespace); err != nil { // it deployed a Helix of its own under the name helix
			return err
		}
	}
	keys := map[string]official.ServiceKey{}
	for _, id := range ids {
		keys[id.Member] = official.ServiceKey{Secret: id.Secret, Path: id.KeyFile, Extra: id.extraKeys()}
	}

	r, err := renderOfficial(m, l, e, e.Name, "", ctx, false, local, keys)
	if err != nil {
		return err
	}
	if r.dev {
		if err := ensureAppEnvRefs(r.objs, m, e.Name, ctx, e.Namespace, dry); err != nil {
			return err
		}
		if err := ensureGeneratedSecrets(r.objs, ctx, e.Namespace, dry); err != nil {
			return err
		}
		if err := ensureDevRedirects(m, desc, e.Name, ctx, r.keycloak, r.origins, dry); err != nil {
			return err
		}
	}
	live, _, err := official.FetchLive(ctx, e.Namespace, kindsOf(r.objs))
	if err != nil {
		return err
	}
	plan := official.Plan(r.objs, live)
	todo := map[string]string{}
	for _, p := range plan {
		if p.Action != "unchanged" {
			todo[p.Key] = p.Action
		}
	}
	var apply []official.Object
	for _, o := range r.objs {
		if todo[official.Key(official.Normalize(o))] != "" {
			apply = append(apply, official.Normalize(o))
		}
	}
	sortForApply(apply)
	ui.Note("%s on %s (%s): %d unchanged, %d to apply (of %d rendered objects)", c.Verb.Name, e.Name, ctx, len(plan)-len(apply), len(apply), len(r.objs))
	for _, s := range r.skipped {
		ui.Sub("left as it is: %s", s)
	}

	if err := pullMissing(apply, dry); err != nil {
		return err
	}
	if len(apply) > 0 {
		for _, o := range apply {
			k := official.Key(o)
			mark := ui.Yellow("~")
			if todo[k] == "create" {
				mark = ui.Green("+")
			}
			ui.Out("  %s %s", mark, k)
		}
		list, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": apply})
		args := []string{"--context", ctx, "-n", e.Namespace, "apply", "-f", "-"}
		if dry {
			args = append(args, "--dry-run=server")
		}
		res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: args, Stdin: string(list), Timeout: 5 * time.Minute})
		if err != nil {
			return fmt.Errorf("kubectl apply: %w\n%s", err, strings.TrimSpace(res.Stderr))
		}
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			ui.Sub("%s", line)
		}
	}
	var olds []string
	if !c.Bool("keep-superseded") {
		olds = superseded(r.objs, ctx, e.Namespace)
	}
	if dry {
		for _, old := range olds {
			ui.Sub("would scale deployment/%s to 0 once deployment/%s-worker is ready (it polls the same task queue)", old, old)
		}
		for _, id := range ids {
			ui.Sub("would register workflow client %s in %s and grant it workflow.call on %d site(s)", id.ClientID, r.iamOrigin, len(id.Sites))
		}
		ui.OK("dry run: the API server accepted %d object(s); nothing was changed", len(apply))
		if err := deploy.RunStage(m, hookVars, "post_apply", true); err != nil {
			return err
		}
		return deploy.RunStage(m, hookVars, "post_deploy", true)
	}

	// What an app needs before it can become ready (a schema another tool owns, a restricted login): after the objects exist, before
	// the deploy waits for them, since a post_deploy hook would come too late.
	if !c.Bool("no-hooks") {
		if err := deploy.RunStage(m, hookVars, "post_apply", false); err != nil {
			return err
		}
	}

	var rolled []string
	for _, o := range apply {
		if o["kind"] == "Deployment" {
			rolled = append(rolled, name(o))
		}
	}
	// A licensed product ([product.*], such as the cluster console) needs a license this namespace may not have: it is waited on
	// briefly, and when it does not become ready the deploy goes on with a warning instead of stopping before the clients and hooks.
	products := map[string]string{}
	for key, p := range desc.Product {
		if p.App != "" {
			products[official.K8sName(p.App)] = key
		}
	}
	for _, d := range rolled {
		ui.Step("waiting for deployment/%s", d)
		wait := timeout
		if _, ok := products[d]; ok && wait > 2*time.Minute {
			wait = 2 * time.Minute
		}
		if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", e.Namespace, "rollout", "status", "deployment/" + d,
			"--timeout", wait.String()}, Timeout: wait + time.Minute}); err != nil {
			if key, ok := products[d]; ok {
				ui.Warn("deployment/%s ([product.%s]) is not ready after %s: a licensed product runs only with its license; the deploy goes on without it", d, key, wait)
				continue
			}
			return fmt.Errorf("deployment/%s did not become ready: %w\n%s", d, err, strings.TrimSpace(res.Stderr+res.Stdout))
		}
	}

	for _, old := range olds {
		if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", e.Namespace, "rollout", "status", "deployment/" + old + "-worker",
			"--timeout", timeout.String()}, Timeout: timeout + time.Minute}); err != nil {
			return fmt.Errorf("deployment/%s-worker is not ready, so deployment/%s keeps running: %w\n%s", old, old, err, strings.TrimSpace(res.Stderr+res.Stdout))
		}
		ui.Step("deployment/%s is replaced by deployment/%s-worker: scaling it to 0 (the Deployment is kept; --keep-superseded leaves it running)", old, old)
		if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", e.Namespace, "scale", "deployment/" + old, "--replicas=0"}}); err != nil {
			return fmt.Errorf("scale deployment/%s: %w\n%s", old, err, strings.TrimSpace(res.Stderr))
		}
	}

	// The IAM reads its configuration at start: when this deploy changed it (a catalog read from a new image, a new
	// application), restart the IAM so the registrations below see it.
	if todo[official.Key(official.Normalize(official.Object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "mycel-iam-configuration", "namespace": e.Namespace}}))] != "" {
		for _, a := range desc.App {
			if a.Kind != "iam" {
				continue
			}
			n := official.K8sName(a.Name)
			ui.Step("the IAM configuration changed: restarting deployment/%s", n)
			if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", e.Namespace, "rollout", "restart", "deployment/" + n}}); err != nil {
				return fmt.Errorf("restart deployment/%s: %w\n%s", n, err, strings.TrimSpace(res.Stderr))
			}
			if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", e.Namespace, "rollout", "status", "deployment/" + n,
				"--timeout", timeout.String()}, Timeout: timeout + time.Minute}); err != nil {
				return fmt.Errorf("deployment/%s did not become ready: %w\n%s", n, err, strings.TrimSpace(res.Stderr+res.Stdout))
			}
		}
	}

	actor, password := "", ""
	if con := m.C.Fabric.Console; con != nil {
		actor, password = con.PushActor, con.PushPassword
	}
	if r.dev {
		// the first administrator (made at boot, or by the reference tool) and no grant of a removed role (C.20)
		if err := settleIAM(m, l, desc, e.Name, ctx, e.Namespace, r.iamOrigin, actor, password); err != nil {
			return err
		}
	}
	if len(ids) > 0 || len(clients) > 0 {
		if err := provisionIdentities(ids, r.iamOrigin, actor, password, ctx, e.Namespace); err != nil {
			return fmt.Errorf("workflow clients: %w", err)
		}
		if err := provisionClients(clients, m.Overlay.ServiceRoles, r.iamOrigin, r.iamOrigin, actor, password, ctx, e.Namespace); err != nil {
			return fmt.Errorf("service clients: %w", err)
		}
	}

	if !c.Bool("no-hooks") {
		if err := deploy.RunStage(m, hookVars, "post_deploy", false); err != nil {
			return err
		}
	}
	if len(ids) > 0 || len(clients) > 0 {
		// after the hooks, which may record the tenant's first Forms Policy administrator (the deploy actor)
		provisionFormsPolicy(m.Overlay.FormsPolicy, r.origins, r.iamOrigin, actor, password)
	}
	if r.dev {
		// after the hooks, which invite the dev logins: every role of every app for [dev_access] all_roles (C.20)
		if err := grantDevAccess(m.Overlay.DevAccess, r.iamOrigin, actor, password); err != nil {
			ui.Warn("dev access: %v", err)
		}
	}
	ui.OK("%s is deployed: release %s, %d object(s) applied, %d rolled out", e.Name, r.version, len(apply), len(rolled))
	return nil
}

// superseded lists the running Deployments a rendered worker replaces: an
// old-layout Deployment named like the worker without its "-worker" suffix that
// the renderer does not render, so both would poll the same task queue.
func superseded(objs []official.Object, ctx, ns string) []string {
	rendered := map[string]bool{}
	for _, o := range objs {
		if o["kind"] == "Deployment" {
			rendered[name(o)] = true
		}
	}
	var out []string
	for _, o := range objs {
		n := name(o)
		if o["kind"] != "Deployment" || !strings.HasSuffix(n, "-worker") {
			continue
		}
		old := strings.TrimSuffix(n, "-worker")
		if rendered[old] {
			continue
		}
		res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", ns, "get", "deployment", old, "-o", "jsonpath={.spec.replicas}"}})
		if err != nil || strings.TrimSpace(res.Stdout) == "0" || strings.TrimSpace(res.Stdout) == "" {
			continue
		}
		out = append(out, old)
	}
	return out
}

// kindsOf lists the lower-cased kinds of objs, sorted.
func kindsOf(objs []official.Object) []string {
	seen := map[string]bool{}
	var out []string
	for _, o := range objs {
		k := strings.ToLower(fmt.Sprint(o["kind"]))
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// applyOrder puts what a workload refers to before the workload.
var applyOrder = map[string]int{"ServiceAccount": 0, "Role": 1, "RoleBinding": 2, "ConfigMap": 3, "Service": 4, "Deployment": 5, "Ingress": 6}

func sortForApply(objs []official.Object) {
	rank := func(o official.Object) int {
		if r, ok := applyOrder[fmt.Sprint(o["kind"])]; ok {
			return r
		}
		return 9
	}
	sort.SliceStable(objs, func(i, j int) bool {
		if ri, rj := rank(objs[i]), rank(objs[j]); ri != rj {
			return ri < rj
		}
		return official.Key(objs[i]) < official.Key(objs[j])
	})
}

func name(o official.Object) string {
	m, _ := o["metadata"].(map[string]any)
	return fmt.Sprint(m["name"])
}

// pullMissing pulls, with the developer's own Docker login, each image the
// objects run that the local image store lacks. The dev cluster has no image
// pull secret: its kubelet uses the local store (OrbStack, Docker Desktop).
func pullMissing(objs []official.Object, dry bool) error {
	for _, img := range imagesOf(objs) {
		if _, err := sh.Run(sh.Cmd{Name: "docker", Args: []string{"image", "inspect", "--format", "{{.Id}}", img}}); err == nil {
			continue
		}
		if dry {
			ui.Sub("would pull %s", img)
			continue
		}
		ui.Step("pulling %s", img)
		if res, err := sh.Run(sh.Cmd{Name: "docker", Args: []string{"pull", "-q", img}, Timeout: 15 * time.Minute}); err != nil {
			return fmt.Errorf("docker pull %s: %w\n%s (sign in to the registry with your own account: docker login <registry>)", img, err, strings.TrimSpace(res.Stderr))
		}
	}
	return nil
}

// imagesOf lists the distinct container images of the Deployments in objs.
func imagesOf(objs []official.Object) []string {
	seen := map[string]bool{}
	var out []string
	for _, o := range objs {
		if o["kind"] != "Deployment" {
			continue
		}
		spec, _ := o["spec"].(map[string]any)
		tmpl, _ := spec["template"].(map[string]any)
		pod, _ := tmpl["spec"].(map[string]any)
		for _, list := range []string{"initContainers", "containers"} {
			cs, _ := pod[list].([]any)
			for _, c := range cs {
				m, _ := c.(map[string]any)
				if img, _ := m["image"].(string); img != "" && !seen[img] {
					seen[img] = true
					out = append(out, img)
				}
			}
		}
	}
	return out
}

// liveLocalImages maps each member whose Deployment runs a local build (local/<k8s name>:<id>) to that image.
func liveLocalImages(ctx, ns string) map[string]string {
	out, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "deploy", "-o", "json")
	if err != nil {
		return nil
	}
	var list struct {
		Items []struct {
			Spec struct {
				Template struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
					Spec struct {
						Containers []struct {
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(out), &list) != nil {
		return nil
	}
	images := map[string]string{}
	for _, d := range list.Items {
		if len(d.Spec.Template.Spec.Containers) > 0 && strings.HasPrefix(d.Spec.Template.Spec.Containers[0].Image, "local/") {
			images[d.Metadata.Name] = d.Spec.Template.Spec.Containers[0].Image
		}
	}
	return images
}

// layoutMembers are the image-backed members and the workers the layout deploys.
func layoutMembers(l *official.Layout) []string {
	var out []string
	if ms, err := l.Materializations(); err == nil {
		for _, m := range ms {
			out = append(out, m.Name)
		}
	}
	for w := range l.WorkerImages() {
		out = append(out, w)
	}
	return out
}

// localImagesByMember turns Deployment name → local image into member → image: a local build is tagged
// local/<k8s name of its member>:<id> (local_build.go), so the tag, not the Deployment, names the member.
// keepRunningLocal adds to the built images (member → image) the running local build of each member that keeps it: one
// whose build failed, and, with apps (--app), one that is not among them. It returns the images and a note per member.
func keepRunningLocal(built, running map[string]string, apps []string, failed map[string]bool) (map[string]string, []string) {
	out := map[string]string{}
	for k, v := range built {
		out[k] = v
	}
	var notes []string
	for _, member := range sortedKeys(running) {
		if _, ok := out[member]; ok {
			continue
		}
		switch {
		case failed[member]:
			out[member] = running[member]
			notes = append(notes, fmt.Sprintf("%s did not build, so it keeps its running local build %s", member, running[member]))
		case len(apps) > 0 && !contains(apps, member):
			out[member] = running[member]
			notes = append(notes, fmt.Sprintf("%s keeps its running local build %s (--app)", member, running[member]))
		}
	}
	return out, notes
}

func localImagesByMember(byDeployment map[string]string, members []string) map[string]string {
	byK8s := map[string]string{}
	for _, m := range members {
		byK8s[official.K8sName(m)] = m
	}
	out := map[string]string{}
	for _, img := range byDeployment {
		if m, ok := byK8s[strings.TrimPrefix(imageRepo(img), "local/")]; ok {
			out[m] = img
		}
	}
	return out
}
