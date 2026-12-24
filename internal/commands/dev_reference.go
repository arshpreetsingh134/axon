package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"axon/internal/descriptor"
	"axon/internal/official"
	"axon/internal/sh"
	"axon/internal/ui"
)

// The cluster IAM's first administrator (SPEC.md Appendix C.19). A new cluster IAM makes admin@<cluster>.com its first
// administrator only through the reference tool's deploy, which writes a one-use namespace credential into the IAM's store
// and claims it; nothing else can. So when the IAM has no administrator yet, the dev deploy runs the reference tool's deploy
// once (`mycel env deploy <env> --target k8s --keep-on-failure`), prepared so it can run unattended:
//   - its local platform Postgres credential is set to the cluster's POSTGRES_PASSWORD (the file is backed up first);
//   - every symlink under the members' local sources (such as node_modules/.bin) is moved aside, and put back after;
//   - the cluster's app-env values (the generated service keys among them) are passed in its environment, never on disk.
// It then checks that the IAM has an administrator. Every later deploy finds one and skips this.

// iamAdmins reads the cluster IAM's account state from its database: the setup state and the number of active
// administrators ("" and 0 when the IAM has not created its account yet).
func iamAdmins(container, db string) (state string, admins int, err error) {
	out, err := sh.Output("docker", "exec", container, "psql", "-U", "mycel", "-d", db, "-X", "-tAc",
		`select coalesce(item->'setup_state'->>'S',''), coalesce(item->'active_admin_count'->>'N','0') from mycel_iam.items
		 where sk = 'META' and item->'entity_type'->>'S' = 'security_account' limit 1`)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return "", 0, nil
		}
		return "", 0, err
	}
	parts := strings.SplitN(strings.TrimSpace(out), "|", 2)
	if len(parts) < 2 {
		return "", 0, nil
	}
	n, _ := strconv.Atoi(parts[1])
	return parts[0], n, nil
}

// ensureFirstAdministrator runs the reference tool's deploy once when the cluster IAM has no administrator.
func ensureFirstAdministrator(m *descriptor.Model, l *official.Layout, desc *official.Descriptor, envName, ctx, ns string, dry bool) (ran bool, err error) {
	db := ""
	for _, a := range desc.App {
		if a.Kind == "iam" {
			db = a.DB
		}
	}
	if db == "" {
		return false, nil
	}
	container := descriptor.Slug(m.C.Name) + "-postgres"
	state, admins, err := iamAdmins(container, db)
	if err != nil {
		return false, fmt.Errorf("read the IAM's administrators: %w", err)
	}
	if admins > 0 {
		return false, nil
	}
	img := iamImage(m, l, desc)
	if img == "" {
		// nothing in the repository pins the IAM: the deploy runs a release's image, whose digest names no version. settleIAM
		// waits for the administrator it makes at boot, and falls back to the reference tool when it makes none.
		ui.Note("the cluster IAM has no administrator yet (%s), and no pin names its version: the deploy checks for one after the rollout", or(state, "new"))
		return false, nil
	}
	if iamBootsFirstAdmin(img) {
		// this IAM makes its configured first administrator at boot (C.20): settleIAM checks it after the rollout
		ui.Note("the cluster IAM has no administrator yet (%s): %s makes admin@%s.com one at boot", or(state, "new"), img, m.C.Name)
		return false, nil
	}
	if dry {
		ui.Sub("would run the reference tool's deploy once: the cluster IAM has no administrator yet (%s)", or(state, "new"))
		return false, nil
	}
	return runReferenceFirstAdministrator(m, l, desc, envName, ctx, ns)
}

// runReferenceFirstAdministrator runs the reference tool's deploy once to make the cluster IAM's first administrator.
func runReferenceFirstAdministrator(m *descriptor.Model, l *official.Layout, desc *official.Descriptor, envName, ctx, ns string) (ran bool, err error) {
	_, db := iamApp(desc)
	container := descriptor.Slug(m.C.Name) + "-postgres"
	mycel, err := exec.LookPath("mycel")
	if err != nil {
		return false, fmt.Errorf("the cluster IAM has no administrator yet, and only the reference tool's deploy can make one: install mycel (it is not on PATH) and run again")
	}
	ui.Step("the cluster IAM has no administrator yet: running the reference tool's deploy once to make admin@%s.com its first administrator", m.C.Name)

	pw, ok := developerValue(m, envName, ctx, "POSTGRES_PASSWORD")
	if !ok || pw == "" {
		return false, fmt.Errorf("first administrator: POSTGRES_PASSWORD has no value")
	}
	if err := alignReferencePostgres(descriptor.Slug(m.C.Name), envName, pw); err != nil {
		return false, err
	}
	restore, err := stashSymlinks(m, l)
	if err != nil {
		return false, err
	}
	defer restore()

	env := os.Environ()
	if data, err := readSecretData(ctx, ns, "mycel-app-env"); err == nil {
		for k, v := range data {
			if v != "" && os.Getenv(k) == "" {
				env = append(env, k+"="+v)
			}
		}
	}
	logPath := filepath.Join(os.TempDir(), "axon-reference-deploy-"+time.Now().Format("20060102T150405")+".log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	cmd := exec.Command(mycel, "env", "deploy", envName, "--target", "k8s", "--keep-on-failure")
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = m.Dir, env, logf, logf
	ui.Sub("mycel env deploy %s --target k8s --keep-on-failure (log: %s)", envName, logPath)
	runErr := cmd.Run()
	logf.Close()

	_, admins, err := iamAdmins(container, db)
	if err != nil {
		return true, fmt.Errorf("read the IAM's administrators: %w", err)
	}
	if admins == 0 {
		return true, fmt.Errorf("the reference tool's deploy did not make a first administrator (%v); see %s", runErr, logPath)
	}
	if runErr != nil {
		ui.Note("the reference tool's deploy ended with %v (the rest is redeployed now); the IAM has its first administrator", runErr)
	}
	ui.OK("the cluster IAM's first administrator is admin@%s.com", m.C.Name)
	return true, nil
}

// alignReferencePostgres sets the reference tool's local platform Postgres credential
// (~/.config/mycel/platforms/<cluster>/<env>/postgres-secret.yaml) to the cluster's password, backing the file up first.
func alignReferencePostgres(slug, envName, pw string) error {
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".config", "mycel", "platforms", slug, envName, "postgres-secret.yaml")
	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("the reference tool has no local platform for %s/%s (%s): run `mycel platform init --env %s` once", slug, envName, p, envName)
	}
	re := regexp.MustCompile(`("password"\s*:\s*")[^"]*(")`)
	if !re.Match(b) {
		return fmt.Errorf("%s: no \"password\" entry", p)
	}
	enc, _ := json.Marshal(pw)
	val := strings.Trim(string(enc), `"`)
	next := re.ReplaceAllLiteral(b, []byte(`"password": "`+val+`"`))
	if string(next) == string(b) {
		return nil
	}
	if err := os.WriteFile(p+".bak-"+time.Now().Format("20060102T150405"), b, 0o600); err != nil {
		return err
	}
	return os.WriteFile(p, next, 0o600)
}

// stashSymlinks moves every symlink under the members' local sources aside (the reference tool refuses to copy a source
// tree that holds one) and returns the function that puts them back.
func stashSymlinks(m *descriptor.Model, l *official.Layout) (func(), error) {
	stash := filepath.Join(os.TempDir(), "axon-symlinks-"+time.Now().Format("20060102T150405"))
	type moved struct{ from, to string }
	var done []moved
	seen := map[string]bool{}
	for _, mat := range l.Workflow.Materializations {
		src := mat.LocalCheckoutPath
		if !filepath.IsAbs(src) {
			src = filepath.Join(m.Root, src)
		}
		src = filepath.Join(src, mat.SourcePath)
		if seen[src] {
			continue
		}
		seen[src] = true
		_ = filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if fi.IsDir() && fi.Name() == ".git" {
				return filepath.SkipDir
			}
			if fi.Mode()&os.ModeSymlink == 0 {
				return nil
			}
			to := filepath.Join(stash, strconv.Itoa(len(done)))
			if err := os.MkdirAll(stash, 0o700); err == nil && os.Rename(p, to) == nil {
				done = append(done, moved{p, to})
			}
			return nil
		})
	}
	if len(done) > 0 {
		ui.Sub("moved %d symlink(s) under the members' sources aside for the reference tool (%s); they are put back after", len(done), stash)
	}
	return func() {
		for i := len(done) - 1; i >= 0; i-- {
			if err := os.Rename(done[i].to, done[i].from); err != nil {
				ui.Warn("put back %s: %v (it is in %s)", done[i].from, err, done[i].to)
			}
		}
		_ = os.Remove(stash)
	}, nil
}
