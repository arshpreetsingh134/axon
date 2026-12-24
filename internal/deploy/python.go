package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"axon/internal/sh"
	"axon/internal/ui"
)

// hookPath is the environment that gives a hook a python3 of at least version min ([hooks] python): nothing when min is empty or
// the python3 on PATH is new enough, else a PATH whose first directory holds a python3 that runs a newer interpreter found on PATH
// under its versioned name (python3.12) or by uv. Without one it is an error: a hook would only fail later, less clearly.
func hookPath(min string) ([]string, error) {
	if min == "" {
		return nil, nil
	}
	want, ok := pythonVersion(min)
	if !ok {
		return nil, fmt.Errorf("[hooks] python = %q is not a Python 3 version such as \"3.11\"", min)
	}
	if bin, err := exec.LookPath("python3"); err == nil {
		if minor, ok := interpreterVersion(bin); ok && minor >= want {
			return nil, nil
		}
	}
	bin := findPython(want)
	if bin == "" {
		return nil, fmt.Errorf("they need Python %s or newer ([hooks] python), and neither PATH nor uv has one: install it, e.g. `uv python install %s`", min, min)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, "axon", "hook-python")
	if err := writePythonShims(dir, bin); err != nil {
		return nil, err
	}
	ui.Debug("hooks run python3 as %s", bin)
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}, nil
}

// findPython looks for a Python 3 of at least the minor version want.
func findPython(want int) string {
	for minor := want + 20; minor >= want; minor-- {
		if bin, err := exec.LookPath(fmt.Sprintf("python3.%d", minor)); err == nil {
			if v, ok := interpreterVersion(bin); ok && v >= want {
				return bin
			}
		}
	}
	if sh.Has("uv") {
		if bin, err := sh.Output("uv", "python", "find", "--no-project", fmt.Sprintf(">=3.%d", want)); err == nil {
			if v, ok := interpreterVersion(bin); ok && v >= want {
				return bin
			}
		}
	}
	return ""
}

// writePythonShims writes dir/python3 and dir/python, scripts that run bin (a link would lose a virtual environment's settings).
func writePythonShims(dir, bin string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(bin, "'", `'\''`) + "' \"$@\"\n"
	for _, name := range []string{"python3", "python"} {
		p := filepath.Join(dir, name)
		if cur, err := os.ReadFile(p); err == nil && string(cur) == script {
			continue
		}
		// written aside and renamed, so a hook of another run never reads half a script
		tmp := fmt.Sprintf("%s.%d", p, os.Getpid())
		if err := os.WriteFile(tmp, []byte(script), 0o755); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
	}
	return nil
}

// interpreterVersion asks a Python for its minor version; false when it is not a Python 3 that runs.
func interpreterVersion(bin string) (int, bool) {
	out, err := sh.Output(bin, "-I", "-c", "import sys; print('%d.%d' % sys.version_info[:2])")
	if err != nil {
		return 0, false
	}
	return pythonVersion(out)
}

// pythonVersion is the minor version of "3.<minor>" or "3.<minor>.<patch>".
func pythonVersion(s string) (int, bool) {
	p := strings.Split(strings.TrimSpace(s), ".")
	if len(p) < 2 || p[0] != "3" {
		return 0, false
	}
	n, err := strconv.Atoi(p[1])
	return n, err == nil && n >= 0
}
