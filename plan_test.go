package main

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testEnv isolates a test from the user's configuration, grants, runtime
// directory and profiles. It returns a directory for the test's files, with
// home/ as $HOME, xdg/ as $XDG_CONFIG_HOME and runtime/ as $XDG_RUNTIME_DIR.
func testEnv(t *testing.T) string {
	t.Helper()
	base := tempDir(t)
	for _, dir := range []string{"home", "xdg", "runtime"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	for _, name := range []string{"NIX_PROFILES", "DIRENV_DIFF", "TMUX", "BUBBLE_CONFIG"} {
		t.Setenv(name, "")
	}
	return base
}

// testConfig returns the defaults without network, with the sandbox's home
// in base.
func testConfig(t *testing.T, base string) *Config {
	t.Helper()
	cfg := &Config{Home: filepath.Join(base, "sandbox-home")}
	cfg.Network.Mode = "none"
	if err := cfg.setDefaults(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// dryPlan plans a launch of true from the working directory, with the
// command-line options args.
func dryPlan(t *testing.T, cfg *Config, args ...string) (*plan, error) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cli, err := parseCommandLine(slices.Concat(args, []string{"--no-session", "--", "true"}), cwd)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPlan(cfg, cwd, cli)
	if p != nil {
		t.Cleanup(p.close)
	}
	return p, err
}

// fixture creates entries below base: "dir/", "file", "file=content" and
// "link -> target".
func fixture(t *testing.T, base string, entries ...string) {
	t.Helper()
	for _, entry := range entries {
		var err error
		switch name, target, isLink := strings.Cut(entry, " -> "); {
		case isLink:
			path := filepath.Join(base, name)
			err = os.MkdirAll(filepath.Dir(path), 0o755)
			if err == nil {
				err = os.Symlink(target, path)
			}
		case strings.HasSuffix(entry, "/"):
			err = os.MkdirAll(filepath.Join(base, entry), 0o755)
		default:
			name, content, _ := strings.Cut(entry, "=")
			path := filepath.Join(base, name)
			err = os.MkdirAll(filepath.Dir(path), 0o755)
			if err == nil {
				err = os.WriteFile(path, []byte(content), 0o644)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// mountAt returns the mount at target, or nil.
func mountAt(p *plan, target string) *mount {
	for i := range p.mounts {
		if p.mounts[i].target == target {
			return &p.mounts[i]
		}
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"bwrap", "--setenv", "FOO", "a b", "it's", "", "/nix/store/x-1.0", "$HOME"})
	want := `bwrap --setenv FOO 'a b' 'it'\''s' '' /nix/store/x-1.0 '$HOME'`
	if got != want {
		t.Errorf("shellJoin = %s, want %s", got, want)
	}
}

func TestBwrapArgs(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	fixture(t, base, "repo/.git/", "repo/sub/")
	t.Chdir(filepath.Join(base, "repo", "sub"))
	home := os.Getenv("HOME")
	for _, tc := range []struct {
		args       []string
		want, deny []string
	}{
		{nil, []string{"--unshare-all --die-with-parent --new-session", "--bind " + base + "/repo " + base + "/repo", "--chdir " + base + "/repo/sub -- true"}, []string{"--share-net", "/etc/resolv.conf"}},
		{[]string{"--net", "host"}, []string{"--share-net", "/etc/resolv.conf"}, nil},
		{[]string{"--no-cwd"}, []string{"--chdir " + home + " -- true"}, []string{base + "/repo"}},
	} {
		p, err := dryPlan(t, cfg, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		args := shellJoin(p.bwrapArgs("ENV", nil))
		for _, want := range tc.want {
			if want == "/etc/resolv.conf" && !exists(want) {
				continue
			}
			if !strings.Contains(args, want) {
				t.Errorf("%q: %s lacks %s", tc.args, args, want)
			}
		}
		for _, deny := range tc.deny {
			if strings.Contains(args, deny) {
				t.Errorf("%q: %s contains %s", tc.args, args, deny)
			}
		}
		if !strings.Contains(args, "--ro-bind-data FD "+markerPath) || !strings.Contains(args, "--bind "+cfg.Home+" "+home) {
			t.Errorf("%q: %s lacks the marker or the home", tc.args, args)
		}
	}
}

func TestExplain(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	cfg.Env.Set = map[string]string{"TOKEN": "s3cr3t"}
	t.Chdir(base)
	p, err := dryPlan(t, cfg, "--no-cwd")
	if err != nil {
		t.Fatal(err)
	}
	p.net = &network{mode: "internet", nameserver: netip.MustParseAddr("127.0.0.53")}
	p.opts.docker = true
	var b bytes.Buffer
	if err := p.explain(&b); err != nil {
		t.Fatal(err)
	}
	// Each stage of the launch, and the names of the variables.
	out := b.String()
	for _, want := range []string{"# unconfined:docker: ", " PID\n", " -f - <<'EOF'\n", " TOKEN", "bwrap --args ENV "} {
		if !strings.Contains(out, want) {
			t.Errorf("explain lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cr3t") {
		t.Errorf("explain shows an environment value:\n%s", out)
	}
}

func TestPlanCreatesAndDiscards(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	fixture(t, base, "repo/.git/")
	t.Chdir(filepath.Join(base, "repo"))
	cli, err := parseCommandLine([]string{"--no-session", "--", "true"}, base+"/repo")
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPlan(cfg, base+"/repo", cli)
	if err != nil {
		t.Fatal(err)
	}
	// A dry run only plans: it opens the mount sources, but creates nothing.
	for _, m := range p.mounts {
		if m.kind == dataMount && m.file != nil {
			t.Errorf("planning opened a data file for %s", m.target)
		}
	}
	if exists(cfg.Home) || exists(base+"/runtime/bubble") {
		t.Errorf("planning created the home or the runtime directory")
	}
	if err := p.prepare(); err != nil {
		p.discard()
		t.Fatal(err)
	}
	lock := sessionFile(p.base, p.sid, "lock")
	if !held(lock) || !exists(p.runDir) || !exists(cfg.Home) {
		t.Errorf("missing the lock, runtime directory or home")
	}
	for _, m := range p.mounts {
		if (m.kind == bindMount || m.kind == roBindMount || m.kind == dataMount) && m.file == nil {
			t.Errorf("unpinned mount %s", m.target)
		}
	}
	if args := shellJoin(p.bwrapArgs("3", func(*os.File) string { return "4" })); strings.Contains(args, " FD ") {
		t.Errorf("arguments without descriptors: %s", args)
	}
	p.discard()
	if exists(sessionFile(p.base, p.sid, "")) {
		t.Errorf("discard left the sandbox's directory")
	}

	// A launch that fails after preparing the sandbox removes its directory.
	saved := toolPath
	t.Cleanup(func() { toolPath = saved })
	toolPath = ""
	t.Setenv("PATH", "")
	if p, err = newPlan(cfg, base+"/repo", cli); err != nil {
		t.Fatal(err)
	}
	if _, err := p.run(); err == nil || !strings.Contains(err.Error(), "bwrap is missing") {
		t.Errorf("a launch without bwrap: %v", err)
	}
	if entries, err := os.ReadDir(runtimeBase(cfg.ID)); err != nil || len(entries) > 0 {
		t.Errorf("a failed launch left %v: %v", entries, err)
	}
}
