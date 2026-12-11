package official

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const renderDescriptor = `name = "example"

[[app]]
name = "example.kpi"
host = "kpi"
db = "kpi"
[app.env]
MYCEL_KPI_URL = "http://app-example-kpi:9080"

[[app]]
name = "example.shop.app"
host = "shop"
db = "shop"
[app.env]
API_KEY = "${SHOP_API_KEY}"
PEER_URL = "http://app-example-orders-app:9080"

[[app]]
name = "example.orders.app"
host = "orders"
[app.env]
MODE = "fast"

[[switcher.app]]
app = "example.orders.app"
title = "Orders"
icon = "box"
order = 20

[[switcher.app]]
app = "example.shop.app"
title = "Shop"
icon = "cart"
order = 10

[[switcher.app]]
app = "example.kpi"
title = "KPI"
icon = "chart"
order = 30
`

func renderFixture(t *testing.T) *RenderInput {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mycelfile")
	if err := os.WriteFile(p, []byte(renderDescriptor), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDescriptor(p)
	if err != nil {
		t.Fatal(err)
	}
	return &RenderInput{Namespace: "ns", Domain: "example.test", IngressClass: "traefik", TraefikIP: "10.0.0.9",
		PG:     PG{Host: "pg.example.test", Port: 5432, User: "admin", TLS: "verify-full"},
		Images: map[string]string{"example.shop.app": "reg/shop@sha256:1", "example.orders.app": "reg/orders@sha256:2", "example.kpi": "reg/kpi@sha256:3"},
		Desc:   d, Titles: map[string]string{"example.shop.app": "Example Shop", "example.orders.app": "Example Orders"},
		Tokens: map[string][]string{"example.shop.app": {"shop"}, "example.orders.app": {"orders_core"}}}
}

func byKey(objs []Object) map[string]Object {
	m := map[string]Object{}
	for _, o := range objs {
		m[Key(Normalize(o))] = Normalize(o)
	}
	return m
}

func TestRenderAppCore(t *testing.T) {
	in := renderFixture(t)
	objs, _, skipped := RenderAppCore(in)
	if len(skipped) != 0 || len(objs) != 15 {
		t.Fatalf("%d objects, skipped %v", len(objs), skipped)
	}
	m := byKey(objs)
	d := m["Deployment/app-example-shop-app"]
	pod := d["spec"].(map[string]any)["template"].(map[string]any)
	ann := pod["metadata"].(map[string]any)["annotations"].(map[string]any)
	env := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["env"].([]any)
	var names []string
	vals := map[string]map[string]any{}
	for _, e := range env {
		em := e.(map[string]any)
		names = append(names, em["name"].(string))
		vals[em["name"].(string)] = em
	}
	wantHead := "PORT,MYCEL_HOST_CLIENT_ID,MYCEL_HOST_CLIENT_PROOF_KEY,MYCEL_HOST_IAM_URL,MYCEL_HOST_CALLBACK_URL,MYCEL_HOST_OPERATOR_ROLES,MYCEL_HOST_TITLE,MYCEL_HOST_APPS,MYCEL_HOST_DELEGATION_TARGETS,POSTGRES_PASSWORD_URI,DATABASE_URL,API_KEY,MYCEL_ANONYMOUS_ROUTES"
	if got := strings.Join(names[:13], ","); got != wantHead {
		t.Fatalf("env order:\n got %s\nwant %s", got, wantHead)
	}
	if ref := vals["API_KEY"]["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any); ref["key"] != "SHOP_API_KEY" || ref["name"] != "mycel-app-env" {
		t.Errorf("secret ref %v", ref)
	}
	apps := vals["MYCEL_HOST_APPS"]["value"].(string)
	if !strings.HasPrefix(apps, `{"apps":[{"id":"example.shop.app","title":"Shop"`) {
		t.Errorf("switcher order: %s", apps)
	}
	if ann["mycel.dev/host-apps"] != short16(apps) {
		t.Errorf("host-apps hash")
	}
	if vals["OTEL_SERVICE_NAME"]["value"] != "shop-shop" || vals["MYCEL_HOST_TITLE"]["value"] != "Example Shop" {
		t.Errorf("otel %v title %v", vals["OTEL_SERVICE_NAME"], vals["MYCEL_HOST_TITLE"])
	}
	// orders has no db: no DATABASE_URL
	o := m["Deployment/app-example-orders-app"]
	oenv := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["env"].([]any)
	for _, e := range oenv {
		if e.(map[string]any)["name"] == "DATABASE_URL" {
			t.Error("a member without db got DATABASE_URL")
		}
	}
	// delegation targets: the other switcher apps, in switcher order
	cm := m["ConfigMap/app-example-shop-app-delegation-targets"]
	var tj struct {
		Peers []struct{ App string } `json:"peers"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSuffix(cm["data"].(map[string]any)["targets.json"].(string), "\n")), &tj)
	if len(tj.Peers) != 2 || tj.Peers[0].App != "example.orders.app" || tj.Peers[1].App != "example.kpi" {
		t.Errorf("peers %+v", tj.Peers)
	}
	// the kpi platform app gets the restricted ingress
	ing := m["Ingress/app-example-kpi-ingress"]
	paths := ing["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["http"].(map[string]any)["paths"].([]any)
	if len(paths) != 9 {
		t.Errorf("platform ingress paths %d", len(paths))
	}
}

func TestRenderNetworkPoliciesMirror(t *testing.T) {
	in := renderFixture(t)
	objs, _, _ := RenderAppCore(in)
	nps := byKey(RenderNetworkPolicies(in, objs, "203.0.113.7"))
	for _, want := range []string{
		"NetworkPolicy/allow-app-example-shop-app-egress-to-app-example-orders-app", // from the env URL
		"NetworkPolicy/allow-app-example-orders-app-ingress-from-app-example-shop-app",
		"NetworkPolicy/allow-shop-egress-to-app-example-orders-app", // the module token mirrors the base
		"NetworkPolicy/allow-shop-egress-to-app-example-shop-app",
		"NetworkPolicy/allow-app-example-shop-app-egress-to-managed-postgres",
		"NetworkPolicy/allow-app-example-shop-app-egress-to-azure-frontend",
		"NetworkPolicy/allow-app-example-shop-app-egress-to-app-example-kpi",
		"NetworkPolicy/allow-orders-core-egress-to-app-example-orders-app", // "_" becomes "-"
	} {
		if _, ok := nps[want]; !ok {
			t.Errorf("missing %s", want)
		}
	}
	if _, ok := nps["NetworkPolicy/allow-app-example-orders-app-egress-to-managed-postgres"]; ok {
		t.Error("a member without db may not reach Postgres")
	}
	if _, ok := nps["NetworkPolicy/allow-traefik-ingress-from-app-example-shop-app"]; ok {
		t.Error("the front door's HTTPS edges are not mirrored")
	}
	fe := nps["NetworkPolicy/allow-app-example-shop-app-egress-to-azure-frontend"]
	if b, _ := json.Marshal(fe["spec"]); !strings.Contains(string(b), `"cidr":"203.0.113.7/32"`) {
		t.Errorf("frontend cidr %s", b)
	}
}

func TestPlanDiff(t *testing.T) {
	live := map[string]Object{"Service/a": Normalize(Object{"kind": "Service", "metadata": map[string]any{"name": "a"},
		"spec": map[string]any{"ports": []any{map[string]any{"name": "http", "port": 80}}}})}
	same := Object{"kind": "Service", "metadata": map[string]any{"name": "a"}, "spec": map[string]any{"ports": []any{map[string]any{"name": "http", "port": 80}}}}
	changed := Object{"kind": "Service", "metadata": map[string]any{"name": "a"}, "spec": map[string]any{"ports": []any{map[string]any{"name": "http", "port": 81}}}}
	fresh := Object{"kind": "Service", "metadata": map[string]any{"name": "b"}}
	if p := Plan([]Object{same}, live); p[0].Action != "unchanged" {
		t.Errorf("same: %+v", p)
	}
	if p := Plan([]Object{changed}, live); p[0].Action != "change" || !strings.Contains(p[0].Diffs[0], "ports[http]/port") {
		t.Errorf("changed: %+v", p)
	}
	if p := Plan([]Object{fresh}, live); p[0].Action != "create" {
		t.Errorf("fresh: %+v", p)
	}
}

func TestRenderFabricFillsAndGates(t *testing.T) {
	in := renderFixture(t)
	v := FabricVars{ResourceGroup: "rg-x", FrontendName: "fe-x", DurableClass: "disk", DurableSize: "9Gi",
		Release: map[string]map[string]string{"fabric": {"traefik": "reg/traefik@sha256:aa"}}}
	objs, skipped := RenderFabric(in, v)
	m := byKey(objs)
	svc, ok := m["Service/traefik"]
	if !ok {
		t.Fatalf("no traefik service; skipped %v", skipped)
	}
	ann := svc["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann["service.beta.kubernetes.io/azure-load-balancer-resource-group"] != "rg-x" || ann["service.beta.kubernetes.io/azure-pip-name"] != "fe-x" {
		t.Errorf("traefik annotations %v", ann)
	}
	if svc["metadata"].(map[string]any)["namespace"] != "ns" {
		t.Error("namespace not filled")
	}
	if _, ok := m["Deployment/traefik"]; !ok {
		t.Errorf("traefik deployment missing: %v", skipped)
	}
	// the fixture declares no keycloak, temporal, tracing, clickhouse or helix
	for k := range m {
		for _, absent := range []string{"keycloak", "temporal", "grafana", "tempo", "clickhouse", "helix"} {
			if strings.Contains(k, "/"+absent) {
				t.Errorf("%s rendered without its declaration", k)
			}
		}
	}
	for _, o := range objs {
		if b, _ := json.Marshal(o); strings.Contains(string(b), "{{") {
			t.Errorf("unfilled placeholder in %s", Key(o))
		}
	}
}

func TestRenderDatabases(t *testing.T) {
	in := renderFixture(t)
	cm := Normalize(RenderDatabases(in))
	sql := cm["data"].(map[string]any)["01-databases.sql"].(string)
	if !strings.Contains(sql, "CREATE DATABASE kpi'") || !strings.Contains(sql, "CREATE DATABASE shop'") {
		t.Fatalf("missing databases:\n%s", sql)
	}
	if strings.Index(sql, "CREATE DATABASE kpi'") > strings.Index(sql, "CREATE DATABASE shop'") {
		t.Error("databases must follow descriptor order")
	}
	if strings.Contains(sql, "CREATE DATABASE orders") {
		t.Error("a member without db got a database")
	}
	if n := strings.Count(sql, "\\connect "); n != 3 { // postgres + kpi + shop
		t.Errorf("%d audit connects", n)
	}
	if !strings.HasSuffix(sql, "$;\n") {
		t.Error("file must end after the last audit block")
	}
}

func TestRenderIAMConfig(t *testing.T) {
	in := renderFixture(t)
	people := []DemoPerson{{Email: "z@example.test", Name: "z", Teams: []string{"example.shop.app.access", "unknown.app.access"}},
		{Email: "a@example.test", Name: "a", Teams: []string{"example.kpi.members"}}}
	rt := IAMRuntime{PublicJWK: map[string]json.RawMessage{"example.shop.app": json.RawMessage(`{"kty":"EC"}`)},
		CatalogVersion: map[string]string{}, Subject: map[string]string{"a@example.test": "sub-a"}}
	cm, unknown := RenderIAMConfig(in, people, "realm-x", "client-x", rt)
	data := Normalize(cm)["data"].(map[string]any)
	apps := data["applications.json"].(string)
	if strings.Index(apps, `"example.kpi"`) > strings.Index(apps, `"example.orders.app"`) {
		t.Error("applications must be sorted by id")
	}
	if !strings.Contains(apps, `"catalog_version": "r59de7db43982"`) {
		t.Error("the business catalog version must be computed")
	}
	seed := data["seed.json"].(string)
	if strings.Index(seed, "a@example.test") > strings.Index(seed, "z@example.test") || strings.Contains(seed, "unknown.app.access") {
		t.Errorf("seed order or team filter wrong:\n%s", seed)
	}
	if !strings.Contains(data["providers.json"].(string), `"issuer": "https://keycloak.example.test/realms/realm-x"`) {
		t.Error("provider issuer")
	}
	// the platform catalog's version is computed like every other (SPEC.md Appendix C.10); only keys stay unknown
	if !strings.Contains(apps, `"catalog_version": "`+CatalogVersion([]string{"member", "admin"}, nil, nil)+`"`) {
		t.Error("the platform catalog version must be computed")
	}
	want := map[string]bool{"public key of example.kpi (generated at deploy)": true,
		"public key of example.orders.app (generated at deploy)": true}
	for _, u := range unknown {
		if strings.HasPrefix(u, "catalog version") {
			t.Errorf("reported %q", u)
		}
	}
	// a host key the deploy holds replaces the unknown
	in.HostKeys = map[string]json.RawMessage{"example.kpi": json.RawMessage(`{"kty":"EC","x":"k"}`)}
	cm2, unknown2 := RenderIAMConfig(in, people, "realm-x", "client-x", rt)
	if !strings.Contains(Normalize(cm2)["data"].(map[string]any)["applications.json"].(string), `"x": "k"`) {
		t.Error("the deploy's host key must be listed")
	}
	for _, u := range unknown2 {
		if strings.Contains(u, "example.kpi") {
			t.Errorf("still unknown: %s", u)
		}
	}
	if ann := Normalize(cm)["metadata"].(map[string]any)["annotations"].(map[string]any)["mycel.dev/iam-configuration"]; ann == nil || ann == "" {
		t.Error("a first deploy must record a configuration hash")
	}
	for _, u := range unknown {
		delete(want, u)
	}
	if len(want) != 0 {
		t.Errorf("unreported unknowns %v (got %v)", want, unknown)
	}
}

func TestConsoleTargetsAndTopology(t *testing.T) {
	in := renderFixture(t)
	in.Desc.App = append(in.Desc.App, struct {
		Name     string            `toml:"name"`
		Kind     string            `toml:"kind"`
		Host     string            `toml:"host"`
		DB       string            `toml:"db"`
		Temporal string            `toml:"temporal"`
		Port     int               `toml:"port"`
		Env      map[string]string `toml:"env"`
	}{Name: "example.worker", Kind: "project"})
	in.Desc.FabricOrder = []string{"postgres", "iam", "traefik", "console"}
	if got := in.consoleTargets(); got != "example.kpi=http://app-example-kpi:9080,example.shop.app=http://app-example-shop-app:9080,example.orders.app=http://app-example-orders-app:9080" {
		t.Errorf("targets %s", got)
	}
	topo := in.consoleTopology()
	if !strings.HasPrefix(topo, `{"fabric":["postgres","traefik"],"apps":[`) {
		t.Errorf("topology %s", topo)
	}
	if !strings.Contains(topo, `{"name":"example.worker","kind":"project","modules":[]}`) || !strings.Contains(topo, `{"name":"example.shop.app","kind":"module","host":"shop","modules":["shop"]}`) {
		t.Errorf("topology apps %s", topo)
	}
}

func TestDemoSubject(t *testing.T) {
	// a known version-5 UUID: DNS namespace, name "python.org" (RFC 4122 test vector used by Python's uuid docs)
	h := sha1.New()
	h.Write(dnsNamespace[:])
	h.Write([]byte("python.org"))
	u := h.Sum(nil)[:16]
	u[6] = u[6]&0x0f | 0x50
	u[8] = u[8]&0x3f | 0x80
	if got := fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16]); got != "886313e1-3b8a-5372-9b90-0c9aee199e5d" {
		t.Fatalf("uuid5 construction: %s", got)
	}
	a, b := DemoSubject("realm", "Person@Example.test"), DemoSubject("realm", "person@example.test")
	if a != b || len(a) != 36 || a[14] != '5' {
		t.Errorf("subject %s / %s", a, b)
	}
	if DemoSubject("other", "person@example.test") == a {
		t.Error("the realm must change the subject")
	}
}

func TestRenderWorkersTakeEnvironmentOverrides(t *testing.T) {
	in := renderFixture(t)
	p := filepath.Join(t.TempDir(), "mycelfile")
	desc := renderDescriptor + `
[[app]]
name = "example.jobs.worker"
kind = "project"
temporal = "temporal:7233"
[app.env]
TASK_QUEUE = "example"
`
	if err := os.WriteFile(p, []byte(desc), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDescriptor(p)
	if err != nil {
		t.Fatal(err)
	}
	in.Desc = d
	in.Images["example.jobs.worker"] = "reg/jobs@sha256:4"
	in.AppEnv = map[string]map[string]string{"example.jobs.worker": {"AUTH_MODE": "legacy", "TASK_QUEUE": "dev-queue"}}
	objs, _ := RenderWorkers(in)
	dep := byKey(objs)["Deployment/app-example-jobs-worker"]
	if dep == nil {
		t.Fatalf("no worker Deployment rendered: %v", objs)
	}
	env := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["env"].([]any)
	got := map[string]string{}
	var order []string
	for _, e := range env {
		m := e.(map[string]any)
		got[fmt.Sprint(m["name"])] = fmt.Sprint(m["value"])
		order = append(order, fmt.Sprint(m["name"]))
	}
	if got["AUTH_MODE"] != "legacy" || got["TASK_QUEUE"] != "dev-queue" {
		t.Fatalf("overrides not applied: %v", got)
	}
	for i := 1; i < len(order); i++ {
		if order[i-1] > order[i] {
			t.Fatalf("env not sorted: %v", order)
		}
	}
}

// The access catalog label must be strict JSON: the quotes a CSV-parsed build arg loses make it unreadable.
func TestParseCatalogIsStrict(t *testing.T) {
	c, err := ParseCatalog(`{"version":1,"roles":["access","admin","workflow-worker"],"role_permissions":{"workflow-worker":["workflow.call"]},"teams":[{"name":"access","roles":["access"]}]}`)
	if err != nil || len(c.Roles) != 3 || c.RolePermissions["workflow-worker"][0] != "workflow.call" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := ParseCatalog(`{"version":1,"roles":["access",admin,"workflow-worker"]}`); err == nil {
		t.Fatal("a label without its quotes was accepted")
	}
}

// A workflow client's key Secret is mounted read-only at the directory of its key file, readable by the worker's group.
func TestRenderWorkersMountsTheServiceKey(t *testing.T) {
	in := &RenderInput{Namespace: "ns", Images: map[string]string{"shop.wfc": "img@sha256:1"}, Desc: &Descriptor{},
		ServiceKeys: map[string]ServiceKey{"shop.wfc": {Secret: "app-shop-wfc-service-key", Path: "/var/run/secrets/shop/key.pem", Extra: []string{"billing.pem"}}}}
	in.Desc.App = append(in.Desc.App, struct {
		Name     string            `toml:"name"`
		Kind     string            `toml:"kind"`
		Host     string            `toml:"host"`
		DB       string            `toml:"db"`
		Temporal string            `toml:"temporal"`
		Port     int               `toml:"port"`
		Env      map[string]string `toml:"env"`
	}{Name: "shop.wfc", Kind: "project"})
	objs, _ := RenderWorkers(in)
	var pod map[string]any
	for _, o := range objs {
		if o["kind"] == "Deployment" {
			pod = o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		}
	}
	if pod == nil {
		t.Fatal("no worker Deployment")
	}
	vol := pod["volumes"].([]any)[0].(map[string]any)["secret"].(map[string]any)
	mnt := pod["containers"].([]any)[0].(map[string]any)["volumeMounts"].([]any)[0].(map[string]any)
	if vol["secretName"] != "app-shop-wfc-service-key" || mnt["mountPath"] != "/var/run/secrets/shop" || mnt["readOnly"] != true ||
		pod["securityContext"].(map[string]any)["fsGroup"] != 65532 {
		t.Fatalf("volume %v mount %v pod %v", vol, mnt, pod["securityContext"])
	}
	if items := vol["items"].([]any); len(items) != 2 || items[1].(map[string]any)["key"] != "billing.pem" || items[1].(map[string]any)["path"] != "billing.pem" {
		t.Fatalf("items %v", items)
	}
}

// An app the switcher does not list still runs: RenderAppCore renders every [[app]] with a host that is not a worker project, and the
// switcher only decides the list each member shows (MYCEL_HOST_APPS).
func TestRenderAppCoreRendersAppsOutsideTheSwitcher(t *testing.T) {
	desc := renderDescriptor + `
[[app]]
name = "example.ledger.app"
host = "ledger"

[[app]]
name = "example.jobs.wfc"
kind = "project"
`
	p := filepath.Join(t.TempDir(), "mycelfile")
	if err := os.WriteFile(p, []byte(desc), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDescriptor(p)
	if err != nil {
		t.Fatal(err)
	}
	in := renderFixture(t)
	in.Desc = d
	in.Images["example.ledger.app"] = "reg/ledger@sha256:4"
	in.Images["example.jobs.wfc"] = "reg/jobs@sha256:5"
	objs, _, skipped := RenderAppCore(in)
	if len(skipped) != 0 {
		t.Fatalf("skipped %v", skipped)
	}
	m := byKey(objs)
	dep, ok := m["Deployment/app-example-ledger-app"]
	if !ok {
		t.Fatalf("the app outside the switcher is not rendered: %v", keysOf(m))
	}
	if _, ok := m["Deployment/app-example-jobs-wfc"]; ok {
		t.Fatal("a worker project is not an app-core member")
	}
	env := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["env"].([]any)
	for _, e := range env {
		em := e.(map[string]any)
		if em["name"] == "MYCEL_HOST_APPS" {
			v, _ := em["value"].(string)
			if strings.Contains(v, "example.ledger.app") || !strings.Contains(v, "example.shop.app") {
				t.Fatalf("MYCEL_HOST_APPS is the switcher's list only: %s", v)
			}
			return
		}
	}
	t.Fatal("no MYCEL_HOST_APPS")
}

func keysOf(m map[string]Object) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// App core 0.2.0-rc.31 scopes an API page to HTTP methods, so one path is listed once per method set. The IAM refuses a
// registration that lists a path twice without them ("a page path is listed twice"), so they must reach applications.json.
func TestRenderIAMConfigKeepsPageMethods(t *testing.T) {
	label := `{"version":1,"roles":["shop-reader","shop-clerk"],"role_permissions":{"shop-reader":["shop.order.read"],"shop-clerk":["shop.order.read","shop.order.edit"]},` +
		`"pages":[{"path":"/","title":"Orders","permission":"shop.order.read","methods":["GET"]},` +
		`{"path":"/api/orders","title":"List orders","permission":"shop.order.read","methods":["GET"]},` +
		`{"path":"/api/orders","title":"Create an order","permission":"shop.order.edit","methods":["POST"]}],` +
		`"teams":[{"name":"readers","roles":["shop-reader"]},{"name":"clerks","roles":["shop-clerk"]}]}`
	c, err := ParseCatalog(label)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Pages) != 3 || len(c.Pages[2].Methods) != 1 || c.Pages[2].Methods[0] != "POST" {
		t.Fatalf("methods not read: %+v", c.Pages)
	}
	in := renderFixture(t)
	in.Catalogs = map[string]Catalog{"example.shop.app": c}
	rt := IAMRuntime{PublicJWK: map[string]json.RawMessage{}, CatalogVersion: map[string]string{}, Subject: map[string]string{}}
	cm, _ := RenderIAMConfig(in, nil, "realm-x", "client-x", rt)
	var doc struct {
		Applications []struct {
			ID    string    `json:"application_id"`
			Pages []iamPage `json:"pages"`
		} `json:"applications"`
	}
	if err := json.Unmarshal([]byte(Normalize(cm)["data"].(map[string]any)["applications.json"].(string)), &doc); err != nil {
		t.Fatal(err)
	}
	var pages []iamPage
	for _, a := range doc.Applications {
		if a.ID == "example.shop.app" {
			pages = a.Pages
		}
	}
	seen := map[string]bool{}
	for _, p := range pages {
		if len(p.Methods) == 0 {
			t.Errorf("page %s lost its methods", p.Path)
		}
		for _, m := range p.Methods {
			if k := p.Path + " " + m; seen[k] {
				t.Errorf("%s listed twice", k)
			} else {
				seen[k] = true
			}
		}
	}
	if len(seen) != 3 {
		t.Errorf("pages %+v", pages)
	}
	// a page without methods (an older image) is written, and versioned, exactly as before
	b, _ := json.Marshal(iamPage{Path: "/", Title: "Workflows", Permission: "workflow_manager.read"})
	if strings.Contains(string(b), "methods") {
		t.Errorf("an older page gained a methods key: %s", b)
	}
}

// A dev render also registers the hosted apps that are not in the switcher; other renders register the switcher only.
func TestIAMAppsInADevRender(t *testing.T) {
	in := renderFixture(t)
	in.Desc.App = append(in.Desc.App, struct {
		Name     string            `toml:"name"`
		Kind     string            `toml:"kind"`
		Host     string            `toml:"host"`
		DB       string            `toml:"db"`
		Temporal string            `toml:"temporal"`
		Port     int               `toml:"port"`
		Env      map[string]string `toml:"env"`
	}{Name: "example.hidden.app", Host: "hidden"}, struct {
		Name     string            `toml:"name"`
		Kind     string            `toml:"kind"`
		Host     string            `toml:"host"`
		DB       string            `toml:"db"`
		Temporal string            `toml:"temporal"`
		Port     int               `toml:"port"`
		Env      map[string]string `toml:"env"`
	}{Name: "example.worker", Kind: "project"})
	has := func(apps []SwitcherApp, id string) bool {
		for _, a := range apps {
			if a.App == id {
				return true
			}
		}
		return false
	}
	if has(iamApps(in), "example.hidden.app") {
		t.Error("a non-dev render must register the switcher's apps only")
	}
	in.RegisterHostedApps = true
	if !has(iamApps(in), "example.hidden.app") || has(iamApps(in), "example.worker") {
		t.Errorf("dev render: %+v", iamApps(in))
	}
}
