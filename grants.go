package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// storeRoot holds bubble's grants, which no sandbox may write: neither an
// agent nor a cloned repository can grant itself access.
func storeRoot() string {
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		config = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(config, "bubble")
}

func grantFile(dir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return filepath.Join(storeRoot(), "projects", hex.EncodeToString(sum[:])+".conf")
}

// findGrants returns the grants file of cwd or of its nearest ancestor with
// one, and that ancestor, or "" for both. A file must resolve within the
// store, and only a missing one leads to the ancestor's.
func findGrants(cwd string) (file, dir string, err error) {
	store, _, err := physicalPath(storeRoot())
	if err != nil {
		return "", "", err
	}
	for dir = filepath.Clean(cwd); dir != "/"; dir = filepath.Dir(dir) {
		candidate := grantFile(dir)
		resolved, _, err := physicalPath(candidate)
		if err != nil {
			return "", "", err
		}
		if !within(resolved, store) {
			return "", "", fmt.Errorf("%s resolves to %s, outside %s", candidate, resolved, store)
		}
		info, err := os.Stat(resolved)
		switch {
		case errors.Is(err, syscall.ENOENT):
			continue
		case err != nil:
			return "", "", err
		case !info.Mode().IsRegular():
			return "", "", fmt.Errorf("%s is not a file", candidate)
		}
		return resolved, dir, nil
	}
	return "", "", nil
}

func loadGrants(cwd string) (*options, error) {
	file, dir, err := findGrants(cwd)
	if err != nil || file == "" {
		return nil, err
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return parseGrants(string(text), file, dir)
}

const grantsTemplate = `# bubble grants for %s
# One launch option per line, such as -w ../other-project; see bubble --help.
`

// editGrants edits the grants that apply to the working directory, unless they
// belong to a directory above its project, which then gets grants of its own.
func editGrants(cfg *Config) (int, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	project, _, err := projectDir(cwd)
	if err != nil {
		return 1, err
	}
	path, dir, err := findGrants(cwd)
	if err != nil {
		return 1, err
	}
	inherited := ""
	if path == "" || !within(dir, project) {
		inherited, path, dir = dir, grantFile(project), project
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 1, err
	}
	// Another edit would overwrite this one's draft.
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 1, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 1, fmt.Errorf("%s: another bubble grants is editing it", path)
	}
	// Launches read the grants while you edit a draft, which replaces them
	// at once.
	text, err := os.ReadFile(path)
	template := ""
	if errors.Is(err, fs.ErrNotExist) {
		template = fmt.Sprintf(grantsTemplate, dir)
		if inherited != "" {
			template += fmt.Sprintf("#\n# Launches here use the grants for %s until you save these.\n", inherited)
		}
		text, err = []byte(template), nil
	}
	draft := path + ".draft"
	if err == nil {
		err = os.WriteFile(draft, text, 0o600)
	}
	if err != nil {
		return 1, err
	}
	defer os.Remove(draft)
	editor := strings.Fields(cmp.Or(strings.TrimSpace(os.Getenv("VISUAL")), strings.TrimSpace(os.Getenv("EDITOR")), "vi"))
	program := editor[0]
	if !strings.Contains(program, "/") {
		if program, err = lookTool(program); err != nil {
			return 1, err
		}
	}
	cmd := exec.Command(program, append(editor[1:], draft)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return 1, fmt.Errorf("%s: %w; the grants stay unchanged", editor[0], err)
	}
	if text, err = os.ReadFile(draft); err != nil {
		return 1, err
	}
	if template != "" && string(text) == template {
		return 0, nil // no grants
	}
	if err := os.Rename(draft, path); err != nil {
		return 1, err
	}
	if err := checkGrants(cfg, cwd, string(text), path, dir); err != nil {
		return 1, fmt.Errorf("%w\nLaunches refuse %s until you fix it", err, path)
	}
	return 0, nil
}

// checkGrants fails for grants that launching from cwd with any profile would
// refuse.
func checkGrants(cfg *Config, cwd, text, file, dir string) error {
	grants, err := parseGrants(text, file, dir)
	if err != nil {
		return err
	}
	profiles := slices.Sorted(maps.Keys(cfg.Profiles))
	// Without --profile, a launch uses the grants' profile or the default.
	if _, ok := cfg.Profiles[cmp.Or(grants.profile, cfg.DefaultProfile)]; !ok {
		profiles = append(profiles, "")
	}
	noSession := false
	for _, profile := range profiles {
		cli := &options{session: &noSession, profile: profile, command: []string{"true"}}
		p, err := newPlan(cfg, cwd, merge(grants, cli))
		if err != nil {
			return err
		}
		p.close()
	}
	return nil
}
