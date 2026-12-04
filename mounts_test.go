package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		path, dir string
		want      bool
	}{
		{"/a", "/a", true},
		{"/a/b", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
		{"/a/..b", "/a", true},
		{"a", "/a", true}, // can't compare
	} {
		if got := within(tc.path, tc.dir); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.path, tc.dir, got, tc.want)
		}
	}
}

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPhysicalPath(t *testing.T) {
	base := tempDir(t)
	fixture(t, base, "target/", "file", "x/y/", "link -> target", "abs -> "+base+"/target", "d -> x/y",
		"dangling -> missing", "loop1 -> loop2", "loop2 -> loop1")
	t.Chdir(base)
	for _, tc := range []struct {
		path, want string
		links      []string
		err        string
	}{
		{base + "/target", base + "/target", nil, ""},
		{"target", base + "/target", nil, ""},
		{base + "/./target//", base + "/target", nil, ""},
		{base + "/link/sub/../f", base + "/target/f", []string{base + "/link"}, ""},
		{base + "/d/..", base + "/x", []string{base + "/d"}, ""},
		{base + "/abs/x", base + "/target/x", []string{base + "/abs"}, ""},
		{base + "/missing/../file", base + "/file", nil, ""},
		{base + "/dangling/x", "", nil, "dangling symlink"},
		{base + "/loop1", "", nil, "too many levels"},
	} {
		got, links, err := physicalPath(tc.path)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("physicalPath(%q): error %v, want %q", tc.path, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want || !reflect.DeepEqual(links, tc.links) {
			t.Errorf("physicalPath(%q) = %q, %q, %v; want %q, %q", tc.path, got, links, err, tc.want, tc.links)
		}
	}
}

func TestAbsolutePath(t *testing.T) {
	base := tempDir(t)
	fixture(t, base, "target/", "file", "x/y/", "x/next/", "d -> x/y", "link -> target")
	t.Chdir(base)
	for _, tc := range []struct{ path, want, err string }{
		{"target", base + "/target", ""},
		{"link/.", base + "/link", ""},
		{"d/../next", base + "/x/next", ""},
		{"file/../target", "", "not a directory"},
		{"missing/../target", "", "no such file"},
	} {
		got, err := absolutePath(tc.path)
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) || tc.err == "" && (err != nil || got != tc.want) {
			t.Errorf("absolutePath(%q) = %q, %v; want %q, %q", tc.path, got, err, tc.want, tc.err)
		}
	}
}

func TestMirrorHostPath(t *testing.T) {
	base := tempDir(t)
	fixture(t, base, "target/", "file", "x/y/", "link -> "+base+"/target", "chain -> link", "d -> x/y",
		"x/y/rel -> ../next", "x/next -> "+base+"/target", "next -> file")
	t.Chdir(base)
	for _, tc := range []struct {
		name, path string
		want       []string
		err        string
	}{
		{"directory", base + "/target", []string{base + "/target"}, ""},
		{"symlink", base + "/link", []string{base + "/link"}, ""},
		{"relative symlink", "link", []string{base + "/link"}, ""},
		{"symlink chain", "chain", []string{base + "/chain", base + "/link"}, ""},
		{"relative symlink in a symlinked directory", "d/rel", []string{base + "/d/rel", base + "/x/next"}, ""},
		{".. after a file", "file/../target", nil, "not a directory"},
		{".. after a missing directory", "missing/../target", nil, "no such file"},
	} {
		got, err := mirrorHostPath(tc.path)
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) || tc.err == "" && (err != nil || !reflect.DeepEqual(got, tc.want)) {
			t.Errorf("%s: mirrorHostPath(%q) = %q, %v; want %q, %q", tc.name, tc.path, got, err, tc.want, tc.err)
		}
	}
}

func TestProjectDir(t *testing.T) {
	base := testEnv(t)
	fixture(t, base, "repo/.git/", "repo/a/b/", "plain/c/", "home/.git/", "home/sub/", "home/proj/.git=gitdir: x\n", "home/proj/x/",
		"to-home -> home", "to-proj -> home/proj")
	for _, tc := range []struct{ cwd, want, physical, err string }{
		{base + "/repo/a/b", base + "/repo", base + "/repo", ""},
		{base + "/repo", base + "/repo", base + "/repo", ""},
		{base + "/plain/c", base + "/plain/c", base + "/plain/c", ""},
		{base + "/home/sub", base + "/home/sub", base + "/home/sub", ""}, // never $HOME's repo
		{base + "/home/proj/x", base + "/home/proj", base + "/home/proj", ""},
		{base + "/to-proj/x", base + "/to-proj", base + "/home/proj", ""},
		{base + "/home", "", "", "contains $HOME"},
		{base + "/to-home", "", "", "contains $HOME"},
		{base, "", "", "contains $HOME"},
		{"/", "", "", "contains $HOME"},
	} {
		got, physical, err := projectDir(tc.cwd)
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) || tc.err == "" && (err != nil || got != tc.want || physical != tc.physical) {
			t.Errorf("projectDir(%q) = %q, %q, %v; want %q, %q, %q", tc.cwd, got, physical, err, tc.want, tc.physical, tc.err)
		}
	}
}

// TestBubbleFiles checks that no writable mount reaches bubble's own files,
// here its configuration.
func TestBubbleFiles(t *testing.T) {
	base := testEnv(t)
	store, other := base+"/denied/store", base+"/other"
	fixture(t, base, "denied/store/sub/", "sub/", "other/", "other/store -> "+store, "link -> other",
		"deep -> denied/store/sub", "dangling -> missing", "repo/.git/")
	t.Chdir(base)
	refused := "would let the sandbox write bubble's"
	for _, tc := range []struct {
		name, config string
		args         []string
		err          string // in the error
		want         string // in the arguments
	}{
		{"read-only ancestor", store, []string{"-r", base}, "", "--ro-bind " + base + " " + base},
		{"writable sibling at its physical path", store, []string{"-w", "link"}, "", "--bind " + other + " " + base + "/link"},
		{"writable ancestor", store, []string{"-w", base + "/denied"}, refused + " " + store, ""},
		{"writable ancestor of a missing path", store + "/missing/file", []string{"-w", store}, refused, ""},
		{"dangling symlink", base + "/dangling/file", []string{"-w", other}, "dangling symlink", ""},
		{"writable path", store, []string{"-w", store}, refused, ""},
		{"through a symlink", store, []string{"-w", other + "/store"}, refused, ""},
		{"inside the path", other + "/store", []string{"-w", store + "/sub"}, refused, ""},
		{"symlink on the way", other + "/store", []string{"-w", other}, refused + " " + other + "/store", ""},
		{"symlink further on the way", base + "/link/store/sub", []string{"-w", other}, refused + " " + other + "/store", ""},
		{".. after a symlink", base + "/deep/../file", []string{"-w", store}, refused, ""},
		{"writable path with .. after a symlink", base + "/deep/../sub", []string{"-w", "deep/../sub"}, refused, ""},
		{"mount with .. after a symlink", other, []string{"-r", "deep/../sub"}, "", "--ro-bind " + store + "/sub " + store + "/sub"},
		{"device that could be replaced", store, []string{"--device", base + "/denied"}, "could replace it in " + base, ""},
		{"grant store", "", []string{"-w", base + "/xdg"}, refused + " " + base + "/xdg/bubble", ""},
		{"runtime directory", "", []string{"-w", base + "/runtime"}, refused + " " + base + "/runtime/bubble", ""},
	} {
		t.Setenv("BUBBLE_CONFIG", tc.config)
		p, err := dryPlan(t, testConfig(t, base), append([]string{"--no-cwd"}, tc.args...)...)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if args := shellJoin(p.bwrapArgs("ENV", nil)); !strings.Contains(args, tc.want) {
			t.Errorf("%s: %s lacks %s", tc.name, args, tc.want)
		}
	}

	t.Setenv("BUBBLE_CONFIG", "")
	cfg := testConfig(t, base)
	fixture(t, base, "xdg/bubble/", "store-link -> xdg/bubble")
	cfg.Home = base + "/store-link/home"
	if _, err := dryPlan(t, cfg, "--no-cwd"); err == nil || !strings.Contains(err.Error(), "home mount of "+cfg.Home+" "+refused) {
		t.Errorf("home in the grant store: %v", err)
	}
	t.Setenv("BUBBLE_CONFIG", base+"/repo/bubble.json")
	t.Chdir(base + "/repo")
	if _, err := dryPlan(t, testConfig(t, base)); err == nil || !strings.Contains(err.Error(), "project mount of "+base+"/repo "+refused) {
		t.Errorf("project containing the configuration: %v", err)
	}
}

func TestConfigMounts(t *testing.T) {
	base := testEnv(t)
	fixture(t, base, "bin/real-git", "bin/git -> real-git", "src/git-wrapper", "src/data/")
	cfg := testConfig(t, base)
	cfg.Mounts = []ConfigMount{{Source: base + "/src/git-wrapper", Target: base + "/bin/git", ResolveTarget: true, Mode: "ro"}}
	cfg.Profiles = map[string]Profile{"1": {Mounts: []ConfigMount{{Source: base + "/src/data", Mode: "rw"}}}}
	p, err := dryPlan(t, cfg, "--no-cwd", "--profile", "1")
	if err != nil {
		t.Fatal(err)
	}
	if m := mountAt(p, base+"/bin/real-git"); m == nil || m.source != base+"/src/git-wrapper" || m.origin != "config" {
		t.Errorf("resolveTarget: %+v", m)
	}
	if m := mountAt(p, base+"/src/data"); m == nil || m.kind != bindMount || m.origin != "profile 1" {
		t.Errorf("profile mount: %+v", m)
	}
	cfg.Mounts[0].Target = base + "/bin/missing"
	if _, err := dryPlan(t, cfg, "--no-cwd"); err == nil || !strings.Contains(err.Error(), "config mount") {
		t.Errorf("resolveTarget of a missing path: %v", err)
	}
	cfg.Mounts = nil
	cfg.Profiles["1"].Mounts[0].Source = base + "/src/missing"
	want := "profile 1 mount of " + base + "/src/missing: no such file or directory"
	if _, err := dryPlan(t, cfg, "--no-cwd", "--profile", "1"); err == nil || err.Error() != want {
		t.Errorf("a missing source: %v, want %s", err, want)
	}
}

func TestSymlinkedProject(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	fixture(t, base, "proj/.git/", "proj/sub/", "link -> proj")
	t.Chdir(base + "/link/sub")
	p, err := dryPlan(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p.project != base+"/link" || p.projectPhysical != base+"/proj" {
		t.Errorf("project %s at %s", p.project, p.projectPhysical)
	}
	args := shellJoin(p.bwrapArgs("ENV", nil))
	for _, want := range []string{
		"--bind " + base + "/proj " + base + "/proj",
		"--bind " + base + "/proj " + base + "/link",
		"--chdir " + base + "/link/sub --",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("%s lacks %s", args, want)
		}
	}

	// A symlink in the project leads the working directory out of it.
	fixture(t, base, "proj/out -> ../data", "data/")
	t.Chdir(base + "/proj/out")
	if _, err := dryPlan(t, cfg); err == nil || !strings.HasSuffix(err.Error(), base+"/data, which the sandbox wouldn't show; add -r . or -w .") {
		t.Errorf("a working directory outside the project: %v", err)
	}
	if _, err := dryPlan(t, cfg, "-r", "."); err != nil {
		t.Errorf("a working directory outside the project, mounted: %v", err)
	}
}

// TestShownSymlinks checks mounts at symlinks that the sandbox shows already,
// onto which bwrap can't mount.
func TestShownSymlinks(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	fixture(t, base, "repo/.git/", "repo/data-link -> ../data", "repo/chain -> data-link", "data/",
		"repo/sub/", "repo/sub-link -> sub", "at/repo-link -> ../repo", "area/proj/.git/", "area/link -> proj",
		"real/sub/", "alt/sub -> ../elsewhere")
	t.Chdir(base + "/repo")
	p, err := dryPlan(t, cfg, "-r", "chain")
	if err != nil {
		t.Fatal(err)
	}
	if m := mountAt(p, base+"/data"); m == nil || m.kind != roBindMount || m.origin != "command line" {
		t.Errorf("the symlinks' target: %+v", m)
	}
	for _, target := range []string{base + "/repo/chain", base + "/repo/data-link"} {
		if m := mountAt(p, target); m != nil {
			t.Errorf("a mount onto a symlink: %+v", m)
		}
	}
	if _, err := dryPlan(t, cfg, "-r", "../data", "-w", "data-link"); err == nil || !strings.Contains(err.Error(), base+"/data is mounted twice") {
		t.Errorf("another mount of the symlinks' target: %v", err)
	}

	// The project through a symlink, whose path the sandbox shows too: there,
	// ../data leads elsewhere.
	t.Chdir(base + "/at/repo-link")
	if p, err = dryPlan(t, cfg, "-r", "chain", "-r", "sub-link"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{base + "/at/data", base + "/at/repo-link/sub"} {
		if m := mountAt(p, target); m == nil || m.kind != roBindMount {
			t.Errorf("from the project's symlink, %s: %+v", target, m)
		}
	}

	// A project through a symlink in a writable mount.
	t.Chdir(base + "/area/link")
	if p, err = dryPlan(t, cfg, "-w", base+"/area"); err != nil {
		t.Fatal(err)
	}
	if mountAt(p, base+"/area/link") != nil || mountAt(p, base+"/area/proj") == nil {
		t.Errorf("a symlinked project: %s", shellJoin(p.bwrapArgs("ENV", nil)))
	}

	// A symlink that another mount shows where the host has a directory.
	cfg.Mounts = []ConfigMount{{Source: base + "/alt", Target: base + "/real", Mode: "ro"}}
	if p, err = dryPlan(t, cfg, "--no-cwd", "-r", base+"/real/sub"); err != nil {
		t.Fatal(err)
	}
	if m := mountAt(p, base+"/elsewhere"); m == nil || m.physical != base+"/real/sub" {
		t.Errorf("below another mount's symlink: %s", shellJoin(p.bwrapArgs("ENV", nil)))
	}

	// A symlink leads a mount below a deeper one, which shows another symlink.
	fixture(t, base, "x/l -> "+base+"/d/e/f/g", "sa/", "sb/g -> "+base+"/q")
	cfg.Mounts = []ConfigMount{
		{Source: base + "/x", Mode: "ro"},
		{Source: base + "/sa", Target: base + "/x/l", Mode: "ro"},
		{Source: base + "/sb", Target: base + "/d/e/f", Mode: "ro"},
	}
	if p, err = dryPlan(t, cfg, "--no-cwd"); err != nil {
		t.Fatal(err)
	}
	if m := mountAt(p, base+"/q"); m == nil || m.physical != base+"/sa" || mountAt(p, base+"/d/e/f/g") != nil {
		t.Errorf("through symlinks of two mounts: %s", shellJoin(p.bwrapArgs("ENV", nil)))
	}

	// A later mount hides the symlink that led a mount elsewhere, or the mount
	// itself.
	fixture(t, base, "y/a/b/l -> "+base+"/t", "sc/", "sd/up -> "+base)
	for _, mounts := range [][]ConfigMount{{
		{Source: base + "/y", Mode: "ro"},
		{Source: base + "/sa", Target: base + "/y/a/b/l/d", Mode: "ro"},
		{Source: base + "/sc", Target: base + "/y/a/b", Mode: "ro"},
	}, {
		{Source: base + "/sd", Target: base + "/m/n", Mode: "ro"},
		{Source: base + "/sa", Target: base + "/m/n/up/m", Mode: "ro"},
	}} {
		cfg.Mounts = mounts
		if _, err := dryPlan(t, cfg, "--no-cwd"); err == nil || !strings.Contains(err.Error(), "config mount of "+base+"/s") {
			t.Errorf("a hidden mount: %v", err)
		}
	}
}

func TestCheckConflicts(t *testing.T) {
	kvm := mount{kind: devBindMount, source: "/dev/kvm", target: "/dev/kvm", physical: "/dev/kvm"}
	p := &plan{mounts: []mount{kvm, kvm}}
	if err := p.checkConflicts(); err != nil || len(p.mounts) != 1 {
		t.Errorf("a repeated device: %v, %d mounts", err, len(p.mounts))
	}
	p.mounts = []mount{kvm, {kind: roBindMount, source: "/dev/kvm", target: "/dev/kvm", physical: "/dev/kvm"}}
	if err := p.checkConflicts(); err == nil {
		t.Errorf("a device and a read-only bind on one target")
	}
}

func TestSharesFiles(t *testing.T) {
	mounts := parseMountinfo(`1 0 8:1 / / rw - ext4 /dev/sda1 rw
2 1 8:2 /@home /home rw - btrfs /dev/sda2 rw
3 1 8:2 /@home/me/.config/bubble /mnt/alias\040dir rw - btrfs /dev/sda2 rw
4 2 0:5 / /home/me/srv rw - tmpfs tmpfs rw
`)
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"/mnt/alias dir/projects", "/home/me/.config/bubble", true}, // a bind of b
		{"/home/me/.config", "/mnt/alias dir", true},
		{"/mnt", "/home/me/.config/bubble/projects", true}, // with a mount of b below
		{"/home/me/Projects", "/home/me/.config/bubble", false},
		{"/home/me/srv/x", "/srv/x", false}, // in other filesystems
	} {
		if got := sharesFiles(mounts, tc.a, tc.b); got != tc.want {
			t.Errorf("sharesFiles(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}

func TestHeldInPlace(t *testing.T) {
	dir := t.TempDir()
	if err := heldInPlace(filepath.Join(dir, "device")); err == nil || !strings.Contains(err.Error(), "could replace it in "+dir) {
		t.Errorf("a path in your directory: %v", err)
	}
	for _, path := range []string{"/", "/dev"} {
		if changeable(path) {
			t.Skipf("%s is yours, as in some sandboxes", path)
		}
	}
	if err := heldInPlace("/dev/null"); err != nil {
		t.Errorf("/dev/null: %v", err)
	}
}

func TestLookTool(t *testing.T) {
	dir := tempDir(t)
	if err := os.WriteFile(dir+"/sh", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if path, _ := lookTool("sh"); path == dir+"/sh" {
		t.Errorf("found a program in a directory of yours")
	}
}
