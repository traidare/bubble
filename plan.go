package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Only root can create this marker on the host. A devShell can set environment
// variables, so they are unsuitable for detecting a sandbox.
const markerPath = "/run/bubble"

func insideSandbox() bool {
	_, err := os.Lstat(markerPath)
	return err == nil
}

type plan struct {
	cfg     *Config
	opts    *options
	profile string
	cwd     string // working directory inside the sandbox
	// project is the shared directory, as cwd reaches it, and projectPhysical
	// its physical path; both are "" with --no-cwd.
	project, projectPhysical string

	sid     string
	session bool
	net     *network
	base    string   // runtimeBase
	runDir  string   // the sandbox's runtime directory, on the host
	lock    *os.File // held by the supervisor while the sandbox runs
	dtach   string
	tools   []string // bubble's own programs that the sandbox runs
	command []string // what bwrap runs

	mounts []mount
	env    map[string]string
}

// newPlan validates mounts and pins existing sources before launch preparation.
func newPlan(cfg *Config, cwd string, o *options) (_ *plan, err error) {
	p := &plan{cfg: cfg, opts: o, profile: cmp.Or(o.profile, cfg.DefaultProfile), cwd: cwd}
	defer func() {
		if err != nil {
			p.close()
		}
	}()
	profile, ok := cfg.Profiles[p.profile]
	if p.profile != "" && !ok {
		return nil, fmt.Errorf("unknown profile %q", p.profile)
	}
	if o.noCwd {
		p.cwd = os.Getenv("HOME")
	} else if p.project, p.projectPhysical, err = projectDir(cwd); err != nil {
		return nil, err
	}
	p.sid = newSessionID()
	p.session = sessionMode(o, cfg.Session.DefaultFor, os.Getenv("TMUX") != "", isTerminal(0) && isTerminal(1))
	if p.net, err = planNetwork(cfg, o); err != nil {
		return nil, err
	}
	p.command = o.command
	if p.session {
		if err := p.planSession(); err != nil {
			return nil, err
		}
	}
	p.base = runtimeBase(cfg.ID)
	p.runDir = sessionFile(p.base, p.sid, "run")
	if err := p.planMounts(profile); err != nil {
		return nil, err
	}
	if p.env, err = p.environment(profile, os.Environ()); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *plan) prepare() error {
	if err := os.MkdirAll(p.cfg.Home, 0o700); err != nil {
		return err
	}
	if err := prepareRuntime(p.base); err != nil {
		return err
	}
	lock, err := createLock(p.base, p.sid)
	if err != nil {
		return err
	}
	p.lock = lock
	if err := os.Mkdir(p.runDir, 0o700); err != nil {
		return err
	}
	return p.prepareMounts()
}

func (p *plan) close() {
	for i := range p.mounts {
		if p.mounts[i].file != nil {
			p.mounts[i].file.Close()
		}
	}
	if p.lock != nil {
		p.lock.Close()
	}
}

func (p *plan) discard() {
	if p.lock != nil {
		removeSession(p.base, p.sid)
	}
	p.close()
}

// pass assigns inherited descriptors. A preview uses nil and shows placeholders.
func (p *plan) bwrapArgs(envFD string, pass func(*os.File) string) []string {
	args := []string{"--args", envFD, "--unshare-all", "--die-with-parent", "--new-session"}
	if p.net.mode != "none" {
		args = append(args, "--share-net")
	}
	for i := range p.mounts {
		args = append(args, p.mounts[i].args(pass)...)
	}
	return slices.Concat(args, []string{"--chdir", p.cwd, "--"}, p.command)
}

func (p *plan) explain(w io.Writer) error {
	if p.opts.docker {
		fmt.Fprintln(w, "# unconfined:docker: containers of the host's Docker daemon run outside the sandbox")
	}
	if p.net.mode == "internet" {
		fmt.Fprintln(w, "# bubble's supervisor runs in new user and network namespaces, which pasta connects:")
		fmt.Fprintln(w, shellJoin(slices.Concat([]string{toolOr("pasta")}, p.net.pastaArgs(), []string{"PID"})))
		fmt.Fprintln(w, "# Then it loads these rules, drops its capabilities, and starts bwrap:")
		fmt.Fprintf(w, "%s -f - <<'EOF'\n%sEOF\n", shellJoin([]string{toolOr("nft")}), p.net.nftRuleset())
	}
	fmt.Fprintf(w, "# FD is a file with the data; ENV sets %s\n", strings.Join(slices.Sorted(maps.Keys(p.env)), " "))
	_, err := fmt.Fprintln(w, shellJoin(append([]string{toolOr("bwrap")}, p.bwrapArgs("ENV", nil)...)))
	return err
}

var toolPath string

// lookTool finds a program that bubble runs in toolPath, which the Nix package
// embeds, or else in PATH, skipping files that a process of yours could change.
func lookTool(name string) (string, error) {
	trusted := filepath.SplitList(toolPath)
	for i, dir := range slices.Concat(trusted, filepath.SplitList(os.Getenv("PATH"))) {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && filepath.IsAbs(path) && info.Mode().IsRegular() && info.Mode()&0o111 != 0 &&
			(i < len(trusted) || fixed(path)) {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s is missing from PATH, or only where a process of yours could change it", name)
}

func toolOr(name string) string {
	if path, err := lookTool(name); err == nil {
		return path
	}
	return name
}

var shellSafePattern = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellJoin joins args into a string that can be pasted into a POSIX shell.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if shellSafePattern.MatchString(arg) {
			quoted[i] = arg
		} else {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}
