package commands

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"axon/internal/descriptor"
	"axon/internal/ui"
)

// The list of secrets a dev deploy checks (SPEC.md Appendix C.18): the developer's own <infra>/axon.env.example when it exists
// (kept out of the repository), else the cluster's <infra>/.env.example. Its sections are
// marked by "# ── Required", "# ── Generated" and "# ── Optional" header lines; a NAME=value line belongs to the section above
// it, and the comment lines right above a name describe it.

type envExampleEntry struct {
	Name, Section, Default string
	Comment                []string
}

var envSection = regexp.MustCompile(`^#\s*──\s*(Required|Generated|Optional)\b`)
var envAssign = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

// readEnvExample parses an .env.example; ok is false when the file does not exist.
func readEnvExample(path string) (entries []envExampleEntry, ok bool, err error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	section := ""
	var comment []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case envSection.MatchString(line):
			section, comment = envSection.FindStringSubmatch(line)[1], nil
		case strings.HasPrefix(line, "#"):
			comment = append(comment, strings.TrimSpace(strings.TrimPrefix(line, "#")))
		case line == "":
			comment = nil
		default:
			if m := envAssign.FindStringSubmatch(line); m != nil {
				entries = append(entries, envExampleEntry{Name: m[1], Section: section, Default: m[2], Comment: comment})
			}
		}
	}
	return entries, true, sc.Err()
}

// checkEnvExample runs before a dev deploy changes anything: it creates <infra>/.env from .env.example when the developer has
// none (mode 0600), stops when a Required name has no value anywhere (secret store, .env, environment), and notes each Required
// value that is empty (allowed; its comment says what waits for it).
func checkEnvExample(m *descriptor.Model, envName, ctx string, dry bool) error {
	// A developer's own list (<infra>/axon.env.example, kept out of the repository) wins over the cluster's .env.example: the
	// shared file stays the one every tool reads, and a file without section markers only seeds a missing .env.
	example := filepath.Join(m.Infra, "axon.env.example")
	if _, err := os.Stat(example); err != nil {
		example = filepath.Join(m.Infra, ".env.example")
	}
	entries, ok, err := readEnvExample(example)
	if err != nil || !ok {
		return err
	}
	envFile := filepath.Join(m.Infra, ".env")
	if _, err := os.Stat(envFile); os.IsNotExist(err) {
		if dry {
			ui.Sub("would create %s from %s", filepath.Join(m.L.Infra, ".env"), filepath.Join(m.L.Infra, filepath.Base(example)))
		} else {
			b, err := os.ReadFile(example)
			if err != nil {
				return err
			}
			if err := os.WriteFile(envFile, b, 0o600); err != nil {
				return err
			}
			ui.Note("created %s from %s: fill its Required values from the team secret store", filepath.Join(m.L.Infra, ".env"), filepath.Base(example))
		}
	}
	var missing, empty []string
	for _, e := range entries {
		if e.Section != "Required" {
			continue
		}
		v, set := developerValue(m, envName, ctx, e.Name)
		if !set && !dry {
			missing = append(missing, e.Name)
		} else if strings.TrimSpace(v) == "" {
			why := ""
			if len(e.Comment) > 0 {
				why = " — " + e.Comment[len(e.Comment)-1]
			}
			empty = append(empty, e.Name+why)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s lacks %s, which %s lists as Required: add each line (copy it from there; an empty value is allowed where its comment says so)",
			filepath.Join(m.L.Infra, ".env"), strings.Join(missing, ", "), filepath.Join(m.L.Infra, filepath.Base(example)))
	}
	for _, e := range empty {
		ui.Note("%s is empty%s", strings.SplitN(e, " — ", 2)[0], suffix(e))
	}
	return nil
}

func suffix(e string) string {
	if p := strings.SplitN(e, " — ", 2); len(p) == 2 {
		return ": " + p[1]
	}
	return ""
}
