package commands

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"axon/internal/descriptor"
	"axon/internal/iamadmin"
	"axon/internal/official"
	"axon/internal/sh"
	"axon/internal/ui"
)

// Dev access (SPEC.md Appendix C.20): a dev namespace stays usable whatever the cluster's catalogs call their roles.
//   - The IAM's first administrator: an IAM that makes its configured person administrator at boot (mycel_app_iam
//     0.2.0-rc.31 and later) needs no reference-tool deploy; older ones still get it (C.19).
//   - Orphans: a grant of a role an app's catalog no longer has makes that IAM refuse every sign-in to the app, and its
//     admin actions cannot end such a grant. The deploy backs the IAM's database up, sets it aside and starts the IAM
//     afresh; everything the deploy registers (apps, service principals, grants, people) is registered again.
//   - [dev_access] all_roles: the logins named there hold every role of every app after each deploy.

// iamBootsFirstAdmin reports whether an IAM image makes its configured first administrator (MYCEL_IAM_FIRST_ADMIN_*) at
// boot: mycel_app_iam 0.2.0-rc.31 and later.
func iamBootsFirstAdmin(img string) bool {
	m := regexp.MustCompile(`mycel_app_iam:(\d+)\.(\d+)\.(\d+)(?:-rc\.(\d+))?`).FindStringSubmatch(img)
	if m == nil {
		return false
	}
	v := []int{}
	for _, s := range m[1:4] {
		n, _ := strconv.Atoi(s)
		v = append(v, n)
	}
	switch {
	case versionLess(v, []int{0, 2, 0}):
		return false
	case versionLess([]int{0, 2, 0}, v):
		return true
	case m[4] == "": // 0.2.0 itself
		return true
	}
	rc, _ := strconv.Atoi(m[4])
	return rc >= 31
}

// iamApp is the cluster's IAM member and its database ("" when the descriptor has no IAM app).
func iamApp(desc *official.Descriptor) (name, db string) {
	for _, a := range desc.App {
		if a.Kind == "iam" {
			return a.Name, a.DB
		}
	}
	return "", ""
}

// iamImage is the image the dev deploy runs the IAM with: its pin, with the overlay's [images] substitutions.
func iamImage(m *descriptor.Model, l *official.Layout, desc *official.Descriptor) string {
	name, _ := iamApp(desc)
	if name == "" {
		return ""
	}
	return m.SubstImage(l.PinnedImages()[name])
}

// settleIAM runs once the IAM is rolled out: it makes sure the IAM has its first administrator, then that no grant
// holds a role missing from an app's catalog (resetting the IAM when one does and [dev_access] allows it).
func settleIAM(m *descriptor.Model, l *official.Layout, desc *official.Descriptor, envName, ctx, ns, iamOrigin, actor, password string) error {
	name, db := iamApp(desc)
	if name == "" || db == "" {
		return nil
	}
	container := descriptor.Slug(m.C.Name) + "-postgres"
	if err := awaitFirstAdministrator(m, l, desc, envName, ctx, ns, container, db); err != nil {
		return err
	}
	if actor == "" || password == "" {
		return nil
	}
	orphans, err := iamOrphans(iamOrigin, actor, password)
	if err != nil {
		ui.Warn("could not check the IAM for grants of removed roles: %v", err)
		return nil
	}
	if len(orphans) == 0 {
		return nil
	}
	ui.Step("the IAM holds %d grant(s) of roles the apps' catalogs no longer have; it refuses every sign-in to those apps", len(orphans))
	for _, o := range orphans {
		ui.Sub("%s", o)
	}
	if !m.Overlay.DevAccess.ResetsIAMOnOrphans() {
		ui.Warn("[dev_access] reset_iam_on_orphans = false: the IAM is left as it is; sign-ins to those apps stay refused")
		return nil
	}
	if err := resetIAM(ctx, ns, official.K8sName(name), container, db); err != nil {
		return fmt.Errorf("reset the IAM: %w", err)
	}
	return awaitFirstAdministrator(m, l, desc, envName, ctx, ns, container, db)
}

// awaitFirstAdministrator waits up to two minutes for the IAM's account to have an administrator (an IAM that makes it
// at boot), and runs the reference tool's deploy (C.19) when it still has none.
func awaitFirstAdministrator(m *descriptor.Model, l *official.Layout, desc *official.Descriptor, envName, ctx, ns, container, db string) error {
	for i := 0; i < 24; i++ {
		if _, admins, err := iamAdmins(container, db); err == nil && admins > 0 {
			return nil
		}
		time.Sleep(5 * time.Second)
	}
	ui.Note("the IAM made no administrator at boot")
	if _, err := runReferenceFirstAdministrator(m, l, desc, envName, ctx, ns); err != nil {
		return err
	}
	return nil
}

// iamOrphans lists "<site>: <role> held by <who>" for every grant of a role an app's current catalog no longer has.
func iamOrphans(iamOrigin, actor, password string) ([]string, error) {
	c, err := signInRetrying(iamOrigin, actor, password)
	if err != nil {
		return nil, err
	}
	acct, err := c.ReadAccount()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, site := range acct.Sites {
		s, err := c.ReadSite(site)
		if err != nil {
			continue
		}
		for _, o := range s.Orphans {
			for _, p := range o.People {
				out = append(out, fmt.Sprintf("%s: %s held by %s", site, o.Code, or(p.Email, p.ID)))
			}
			for _, t := range o.Teams {
				out = append(out, fmt.Sprintf("%s: %s held by team %s", site, o.Code, or(t.Name, t.ID)))
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func signInRetrying(origin, user, password string) (*iamadmin.Client, error) {
	var c *iamadmin.Client
	var err error
	for i := 0; i < 20; i++ { // the IAM may still be starting
		if c, err = iamadmin.SignIn(origin, user, password); err == nil {
			return c, nil
		}
		time.Sleep(6 * time.Second)
	}
	return nil, fmt.Errorf("sign in to %s as %s: %w", origin, user, err)
}

// resetIAM backs the IAM's database up (pg_dump, under ~/.local/state/axon/<namespace>/), sets it aside under
// <db>_old_<time> (kept, never dropped), and starts the IAM on a new empty database of the same name.
func resetIAM(ctx, ns, deployment, container, db string) error {
	stamp := time.Now().Format("20060102_150405")
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".local", "state", "axon", ns)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dump := filepath.Join(dir, db+"-"+stamp+".dump")
	f, err := os.OpenFile(dump, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	res, err := sh.Run(sh.Cmd{Name: "docker", Args: []string{"exec", container, "pg_dump", "-U", "mycel", "-Fc", db}, Out: f, Timeout: 5 * time.Minute})
	f.Close()
	if err != nil {
		return fmt.Errorf("back up database %s: %w\n%s", db, err, strings.TrimSpace(res.Stderr))
	}
	ui.Sub("backed up database %s to %s", db, dump)
	kube := func(args ...string) error {
		res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: append([]string{"--context", ctx, "-n", ns}, args...), Timeout: 4 * time.Minute})
		if err != nil {
			return fmt.Errorf("kubectl %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(res.Stderr+res.Stdout))
		}
		return nil
	}
	if err := kube("scale", "deployment/"+deployment, "--replicas=0"); err != nil {
		return err
	}
	if err := kube("wait", "--for=delete", "pod", "-l", "app="+deployment, "--timeout=120s"); err != nil {
		ui.Note("%v", err) // the pods may carry other labels; the connections are ended below either way
	}
	aside := db + "_old_" + stamp
	for _, q := range []string{
		fmt.Sprintf("select pg_terminate_backend(pid) from pg_stat_activity where datname = '%s' and pid <> pg_backend_pid()", db),
		fmt.Sprintf(`alter database "%s" rename to "%s"`, db, aside),
		fmt.Sprintf(`create database "%s" owner mycel`, db),
	} {
		if res, err := sh.Run(sh.Cmd{Name: "docker", Args: []string{"exec", container, "psql", "-U", "mycel", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-tAc", q}}); err != nil {
			return fmt.Errorf("%s: %w\n%s", q, err, strings.TrimSpace(res.Stderr))
		}
	}
	ui.Sub("set database %s aside as %s; the IAM starts on an empty %s", db, aside, db)
	if err := kube("scale", "deployment/"+deployment, "--replicas=1"); err != nil {
		return err
	}
	return kube("rollout", "status", "deployment/"+deployment, "--timeout=5m")
}

// devRolePlan picks the direct roles a [dev_access] login holds on one app: the roles it holds through a team stay as
// they are; then, in this order, the roles to try first (the approval roles an earlier login was refused, so the logins
// make a maker/checker pair), the direct roles it holds, and the rest of the catalog, each kept while the app's
// permissions the login holds stay within budget. An app's session carries one grant per permission, and a browser drops
// a session cookie over 4 KB (about 22 grants), so a login holding every permission of a large catalog cannot sign in.
func devRolePlan(roles []iamadmin.SiteRole, viaTeam, direct map[string]bool, first []string, budget int) (want, left []string) {
	perms := map[string][]string{}
	order := []string{}
	for _, r := range roles {
		perms[r.Code] = r.Permissions
	}
	seen := map[string]bool{}
	add := func(code string) {
		if _, ok := perms[code]; ok && !seen[code] && !viaTeam[code] {
			seen[code] = true
			order = append(order, code)
		}
	}
	for _, c := range first {
		add(c)
	}
	for _, r := range roles {
		if direct[r.Code] {
			add(r.Code)
		}
	}
	for _, r := range roles {
		add(r.Code)
	}
	held := map[string]bool{}
	for c := range viaTeam {
		for _, p := range perms[c] {
			held[p] = true
		}
	}
	for _, c := range order {
		n := 0
		for _, p := range perms[c] {
			if !held[p] {
				n++
			}
		}
		if budget > 0 && len(held)+n > budget {
			left = append(left, c)
			continue
		}
		for _, p := range perms[c] {
			held[p] = true
		}
		want = append(want, c)
	}
	return want, left
}

// grantDevAccess gives each login of [dev_access] all_roles the roles of every app the IAM knows, within the app's
// permission budget (devRolePlan): it sets the login's direct roles on each app where they differ. A role the IAM
// refuses (an account administrator may not hold an approval role) is reported and tried first for the next login. A
// login that is not in the account yet (the post_deploy hooks invite the dev logins) is reported and skipped.
func grantDevAccess(cfg descriptor.DevAccessConfig, iamOrigin, actor, password string) error {
	emails := cfg.AllRoles
	if len(emails) == 0 || actor == "" || password == "" {
		return nil
	}
	budget := cfg.PermissionBudget()
	c, err := signInRetrying(iamOrigin, actor, password)
	if err != nil {
		return err
	}
	acct, err := c.ReadAccount()
	if err != nil {
		return err
	}
	ui.Step("dev access: the roles of every app (up to %d permissions an app) for %s", budget, strings.Join(emails, ", "))
	sites := append([]string{}, acct.Sites...)
	sort.Strings(sites)
	views := map[string]*iamadmin.Site{}
	for _, site := range sites {
		if s, err := c.ReadSite(site); err == nil && len(s.Roles) > 0 {
			views[site] = s
		}
	}
	refusedEarlier := map[string][]string{} // site → roles the IAM refused to an earlier login
	for _, email := range emails {
		var person *iamadmin.Person
		for i := range acct.People {
			if strings.EqualFold(acct.People[i].Email, email) {
				person = &acct.People[i]
			}
		}
		if person == nil {
			ui.Sub("%s is not in the IAM account yet; skipped", email)
			continue
		}
		changed := 0
		var refused, over []string
		for _, site := range sites {
			s := views[site]
			if s == nil {
				continue
			}
			viaTeam, direct := map[string]bool{}, map[string]bool{}
			for _, a := range person.Access {
				if a.Site != site {
					continue
				}
				if a.Via == "" {
					direct[a.Role] = true
				} else {
					viaTeam[a.Role] = true
				}
			}
			want, left := devRolePlan(withoutRoles(s.Roles, cfg.SkipRoles), viaTeam, direct, refusedEarlier[site], budget)
			for _, r := range left {
				over = append(over, site+" "+r)
			}
			if sameSet(want, direct) {
				continue
			}
			changed++
			if _, err := c.Act(site, "grant", url.Values{"target": {person.Email}, "role": want}); err == nil {
				endDirectRoles(c, site, person.Email, direct, want)
				continue
			}
			// refused as a whole: build the set up one role at a time and keep what the IAM allows
			kept := []string{}
			for _, r := range want {
				try := append(append([]string{}, kept...), r)
				if _, err := c.Act(site, "grant", url.Values{"target": {person.Email}, "role": try}); err != nil {
					refused = append(refused, site+" "+r+": "+refusalReason(err))
					refusedEarlier[site] = append(refusedEarlier[site], r)
					continue
				}
				kept = try
			}
			endDirectRoles(c, site, person.Email, direct, kept)
		}
		ui.Sub("%s: direct roles set on %d app(s)", email, changed)
		for _, r := range refused {
			ui.Sub("  not granted, the IAM refuses it: %s", r)
		}
		if len(over) > 0 {
			ui.Sub("  left out to keep each app's session under its size limit (%d): %s", len(over), strings.Join(over, ", "))
		}
	}
	return nil
}

// withoutRoles is a site's roles less the [dev_access] skip_roles.
func withoutRoles(roles []iamadmin.SiteRole, skip []string) []iamadmin.SiteRole {
	if len(skip) == 0 {
		return roles
	}
	out := make([]iamadmin.SiteRole, 0, len(roles))
	for _, r := range roles {
		keep := true
		for _, s := range skip {
			if strings.EqualFold(strings.TrimSpace(s), r.Code) {
				keep = false
			}
		}
		if keep {
			out = append(out, r)
		}
	}
	return out
}

// endDirectRoles ends the direct roles a login holds on a site beyond keep: an IAM grant only adds roles.
func endDirectRoles(c *iamadmin.Client, site, target string, direct map[string]bool, keep []string) {
	kept := map[string]bool{}
	for _, r := range keep {
		kept[r] = true
	}
	for _, r := range sortedKeys(direct) {
		if kept[r] {
			continue
		}
		if _, err := c.Act(site, "end_role", url.Values{"target": {target}, "role": {r},
			"reason": {"dev access: over the app's permission budget ([dev_access] max_permissions)"}}); err != nil {
			ui.Warn("%s on %s: end %s: %v", target, site, r, err)
		}
	}
}

func sameSet(list []string, set map[string]bool) bool {
	if len(list) != len(set) {
		return false
	}
	for _, x := range list {
		if !set[x] {
			return false
		}
	}
	return true
}

// refusalReason is the IAM's own sentence from a refused action ("IAM refused: <reason>"), or the error.
func refusalReason(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "IAM refused: "); i >= 0 {
		msg = msg[i+len("IAM refused: "):]
		for _, end := range []string{" (", "."} { // the sentence, without its parenthesised rule name
			if j := strings.Index(msg, end); j > 0 {
				msg = msg[:j]
			}
		}
	}
	return strings.TrimSpace(msg)
}
