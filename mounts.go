package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	oPath = 0o10000000 // O_PATH, missing from syscall
	wOK   = 2          // W_OK, missing from syscall
)

var systemPaths = []string{
	"/bin", "/usr/bin", "/lib", "/lib64", "/usr/lib", "/usr/lib64",
	"/etc/group", "/etc/passwd", "/etc/hosts", "/etc/localtime", "/etc/fonts",
	"/etc/ca-certificates", "/etc/ssl", "/etc/static/ssl", "/etc/pki",
	"/nix", "/etc/nix", "/etc/static/nix",
}

type mountKind string

const (
	bindMount    mountKind = "--bind"
	roBindMount  mountKind = "--ro-bind"
	devBindMount mountKind = "--dev-bind"
	dataMount    mountKind = "--ro-bind-data"
	tmpfsMount   mountKind = "--tmpfs"
	procMount    mountKind = "--proc"
	devMount     mountKind = "--dev"
	symlinkMount mountKind = "--symlink"
)

type mount struct {
	kind     mountKind
	source   string // a host path, or a symlink's content
	target   string
	origin   string
	strict   bool     // the source must not lead through symlinks
	file     *os.File // bind source or anonymous data file inherited by bwrap
	physical string   // resolved bind source, empty for other kinds
	data     []byte
}

func (m *mount) args(pass func(*os.File) string) []string {
	switch m.kind {
	case bindMount, roBindMount:
		if pass != nil {
			return []string{string(m.kind) + "-fd", pass(m.file), m.target}
		}
		return []string{string(m.kind), cmp.Or(m.physical, m.source), m.target}
	case dataMount:
		fd := "FD"
		if pass != nil {
			fd = pass(m.file)
		}
		return []string{string(m.kind), fd, m.target}
	case devBindMount, symlinkMount:
		return []string{string(m.kind), m.source, m.target}
	}
	return []string{string(m.kind), m.target}
}

func (p *plan) planMounts(profile Profile) error {
	add := func(m mount) { p.mounts = append(p.mounts, m) }
	add(mount{kind: devMount, target: "/dev", origin: "system"})
	add(mount{kind: procMount, target: "/proc", origin: "system"})
	add(mount{kind: tmpfsMount, target: "/tmp", origin: "system"})
	add(mount{kind: symlinkMount, source: "/run", target: "/var/run", origin: "system"})
	paths := slices.Clone(systemPaths)
	paths = append(paths, strings.Fields(os.Getenv("NIX_PROFILES"))...)
	if p.net.mode == "host" {
		paths = append(paths, "/etc/resolv.conf")
	}
	seen := map[string]bool{}
	for _, path := range paths {
		if seen[path] {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			seen[path] = true
			add(mount{kind: roBindMount, source: path, target: path, origin: "system"})
		}
	}
	if p.net.mode == "internet" {
		add(mount{kind: dataMount, target: "/etc/resolv.conf", origin: "network", data: p.net.resolvConf})
	}
	add(mount{kind: dataMount, target: markerPath, origin: "bubble", data: []byte(p.sid + "\n")})
	add(mount{kind: bindMount, source: p.cfg.Home, target: os.Getenv("HOME"), origin: "home"})
	add(mount{kind: bindMount, source: p.runDir, target: sandboxRuntimeDir(), origin: "bubble"})
	for _, path := range p.tools {
		add(mount{kind: roBindMount, source: path, target: path, origin: "bubble"})
	}

	for i, cm := range slices.Concat(p.cfg.Mounts, profile.Mounts) {
		origin := "config"
		if i >= len(p.cfg.Mounts) {
			origin = "profile " + p.profile
		}
		target := cmp.Or(cm.Target, cm.Source)
		if cm.ResolveTarget {
			resolved, err := filepath.EvalSymlinks(target)
			if err != nil {
				return fmt.Errorf("%s mount: %w", origin, err)
			}
			target = resolved
		}
		add(mount{kind: mountModes[cm.Mode], source: cm.Source, target: target, origin: origin})
	}
	for _, m := range p.opts.mounts {
		targets := []string{filepath.Clean(m.source)}
		if !m.strict && m.kind != devBindMount {
			var err error
			if targets, err = mirrorHostPath(m.source); err != nil {
				return m.error(err)
			}
		}
		for _, target := range targets {
			m.target = target
			add(m)
		}
	}
	if p.opts.docker {
		socket, err := dockerSocket()
		if err != nil {
			return err
		}
		add(mount{kind: bindMount, source: socket, target: "/run/docker.sock", origin: "docker"})
	}
	if p.project != "" {
		add(mount{kind: bindMount, source: p.project, target: p.projectPhysical, origin: "project"})
		if p.project != p.projectPhysical {
			add(mount{kind: bindMount, source: p.projectPhysical, target: p.project, origin: "project"})
		}
	}
	if err := p.pinSources(); err != nil {
		return err
	}
	if err := p.followShownSymlinks(); err != nil {
		return err
	}
	if err := p.checkBubbleFiles(); err != nil {
		return err
	}
	if err := p.checkConflicts(); err != nil {
		return err
	}
	return p.checkCwd()
}

// checkCwd fails unless the sandbox shows the working directory, which a
// symlink in the project could lead out of it.
func (p *plan) checkCwd() error {
	if p.project == "" {
		return nil // --no-cwd starts in the sandbox's $HOME
	}
	shown, err := shownPath(p.mounts, p.cwd)
	if err != nil {
		return err
	}
	if m := covering(p.mounts, shown); m != nil && (m.kind == bindMount || m.kind == roBindMount) {
		rel, _ := filepath.Rel(m.target, shown)
		inside, err := os.Stat(filepath.Join(m.physical, rel))
		host, hostErr := os.Stat(p.cwd)
		if err == nil && hostErr == nil && os.SameFile(inside, host) {
			return nil
		}
	}
	physical, _ := filepath.EvalSymlinks(p.cwd)
	return fmt.Errorf("the working directory %s leads to %s, which the sandbox wouldn't show; add -r . or -w .", p.cwd, physical)
}

// Pin bind sources before checking them. bwrap can only bind devices by path,
// so require a device path that the user cannot redirect.
func (p *plan) pinSources() error {
	for i := range p.mounts {
		m := &p.mounts[i]
		switch m.kind {
		case bindMount, roBindMount:
			physical, err := m.open()
			if errors.Is(err, syscall.ENOENT) && (m.origin == "bubble" || m.origin == "home") {
				// prepareMounts rechecks this path after directory creation.
				if m.physical, _, err = physicalPath(m.source); err != nil {
					return m.error(err)
				}
				continue
			} else if err != nil {
				return err
			}
			if m.physical = physical; m.strict && physical != filepath.Clean(m.source) {
				return m.error(fmt.Errorf("resolves to %s; grants must name their targets, not symlinks", physical))
			}
		case devBindMount:
			physical, links, err := physicalPath(m.source)
			if err == nil && m.strict && len(links) > 0 {
				err = fmt.Errorf("resolves to %s; grants must name their targets, not symlinks", physical)
			}
			if err == nil {
				err = heldInPlace(physical)
			}
			if err != nil {
				return fmt.Errorf("--device %s: %w", m.source, err)
			}
			m.source, m.physical = physical, physical
		}
	}
	return nil
}

// Recheck deferred bind paths after directory creation.
func (p *plan) prepareMounts() error {
	for i := range p.mounts {
		m := &p.mounts[i]
		var err error
		switch m.kind {
		case bindMount, roBindMount:
			if m.file != nil {
				continue
			}
			if physical, err := m.open(); err != nil {
				return err
			} else if physical != m.physical {
				return m.error(errors.New("moved while launching"))
			}
		case dataMount:
			m.file, err = dataFile(m.target, m.data)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// open pins m's bind source and returns the path that bwrap will bind.
func (m *mount) open() (string, error) {
	f, err := openPath(m.source, 0)
	if err != nil {
		return "", m.error(err)
	}
	m.file = f
	physical, err := descriptorPath(int(f.Fd()))
	if err != nil {
		return "", m.error(err)
	}
	return physical, nil
}

// error describes err of m's bind source, by option for those of the
// command line and grants.
func (m *mount) error(err error) error {
	if m.origin != "command line" && m.origin != "grants" {
		return fmt.Errorf("%s mount of %s: %w", m.origin, m.source, err)
	} else if m.kind == bindMount {
		return &fs.PathError{Op: "-w", Path: m.source, Err: err}
	}
	return &fs.PathError{Op: "-r", Path: m.source, Err: err}
}

// bwrap cannot mount onto a symlink. Resolve each target through the mounts
// that bwrap applies before it. Order the mounts by the depth of their resolved
// targets, so that bwrap mounts each after those that contain it. A later mount
// must neither hide an earlier one nor change where its target leads.
func (p *plan) followShownSymlinks() error {
	pending := p.mounts
	placed := make([]mount, 0, len(pending))
	var configured []string
	for len(pending) > 0 {
		next, nextTarget := 0, ""
		for i := range pending {
			target, err := shownPath(placed, pending[i].target)
			if err != nil {
				return err
			}
			if i == 0 || depth(target) < depth(nextTarget) {
				next, nextTarget = i, target
			}
		}
		configured = append(configured, pending[next].target)
		pending[next].target = nextTarget
		placed = append(placed, pending[next])
		pending = slices.Delete(pending, next, next+1)
	}
	for i, m := range placed {
		view := slices.Clone(placed[:i])
		for _, later := range placed[i+1:] {
			view = append(view, later)
			target, err := shownPath(view, configured[i])
			if err != nil || target != m.target || later.target != m.target && within(m.target, later.target) {
				return fmt.Errorf("%s mount of %s would hide %s, or a symlink on the way to it", later.origin, later.source, configured[i])
			}
		}
	}
	p.mounts = placed
	return nil
}

// shownPath resolves path through the symlinks that mounts show.
func shownPath(mounts []mount, path string) (string, error) {
	resolved, _, err := resolvePath(path, func(path string) (string, bool, error) {
		link, ok := shownSymlink(mounts, path)
		return link, ok, nil
	})
	return resolved, err
}

func (m *mount) writable() bool {
	return m.kind == devBindMount || m.kind == bindMount
}

// Reject writable mounts overlapping bubble's files, including mount aliases
// and symlinks the sandbox could redirect.
func (p *plan) checkBubbleFiles() error {
	paths := []string{storeRoot(), filepath.Join(runtimeRoot(), "bubble")}
	if config := os.Getenv("BUBBLE_CONFIG"); config != "" {
		paths = append(paths, config)
	}
	var denied []string
	for _, path := range paths {
		resolved, links, err := physicalPath(path)
		if err != nil {
			return err
		}
		denied = append(append(denied, resolved), links...)
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	hostMounts := parseMountinfo(string(mountinfo))
	for _, m := range p.mounts {
		if !m.writable() || m.origin == "bubble" {
			continue
		}
		for _, d := range denied {
			if within(m.physical, d) || within(d, m.physical) || sharesFiles(hostMounts, m.physical, d) {
				return fmt.Errorf("%s mount of %s would let the sandbox write bubble's %s", m.origin, m.source, d)
			}
		}
	}
	return nil
}

// hostMount is one of the host's mounts: the directory root of the filesystem
// dev, at point.
type hostMount struct{ dev, root, point string }

func parseMountinfo(mountinfo string) []hostMount {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var mounts []hostMount
	for line := range strings.Lines(mountinfo) {
		// ID, parent ID, major:minor, root, mount point, ...
		if f := strings.Fields(line); len(f) > 4 {
			mounts = append(mounts, hostMount{dev: f[2], root: unescape.Replace(f[3]), point: unescape.Replace(f[4])})
		}
	}
	return mounts
}

// sharesFiles reports whether the paths a and b, without symlinks, lead to
// nested directories of a filesystem, also through different mounts of it,
// such as bind mounts. A bind also binds the mounts below its source.
func sharesFiles(mounts []hostMount, a, b string) bool {
	// shown returns the directories of filesystems that path shows.
	shown := func(path string) []hostMount {
		var dirs []hostMount
		var top *hostMount
		for i, m := range mounts {
			if within(path, m.point) && (top == nil || depth(m.point) >= depth(top.point)) {
				top = &mounts[i]
			} else if within(m.point, path) {
				dirs = append(dirs, m)
			}
		}
		if top != nil {
			rel, _ := filepath.Rel(top.point, path)
			dirs = append(dirs, hostMount{dev: top.dev, root: filepath.Join(top.root, rel)})
		}
		return dirs
	}
	as, bs := shown(a), shown(b)
	for _, x := range as {
		for _, y := range bs {
			if x.dev == y.dev && (within(x.root, y.root) || within(y.root, x.root)) {
				return true
			}
		}
	}
	return false
}

// covering returns the last of mounts that covers path, which hides the
// others, or nil.
func covering(mounts []mount, path string) *mount {
	for i := len(mounts) - 1; i >= 0; i-- {
		if within(path, mounts[i].target) {
			return &mounts[i]
		}
	}
	return nil
}

func depth(path string) int {
	if path = filepath.Clean(path); path == "/" {
		return 0
	}
	return strings.Count(path, "/")
}

// Deduplicate identical binds and reject conflicting mounts on the same target.
func (p *plan) checkConflicts() error {
	byTarget := map[string]mount{}
	var kept []mount
	for _, m := range p.mounts {
		previous, ok := byTarget[m.target]
		switch {
		case !ok:
			byTarget[m.target] = m
			kept = append(kept, m)
		case m.kind == previous.kind && m.physical != "" && m.physical == previous.physical:
			m.file.Close()
		default:
			return fmt.Errorf("%s is mounted twice: by %s (%s) and by %s (%s)", m.target, previous.origin, previous.source, m.origin, m.source)
		}
	}
	p.mounts = kept
	return nil
}

// mirrorHostPath returns the absolute path of path, and each further symlink on
// the way to its target, to mount it at.
func mirrorHostPath(path string) ([]string, error) {
	resolved, err := absolutePath(path)
	if err != nil {
		return nil, err
	}
	targets := []string{resolved}
	for range 40 { // the kernel's limit
		target, err := os.Readlink(resolved)
		if err != nil {
			break // not a symlink
		}
		if !filepath.IsAbs(target) {
			target = filepath.Dir(resolved) + "/" + target
		}
		if resolved, err = absolutePath(target); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(resolved); err != nil || info.Mode()&fs.ModeSymlink == 0 {
			break // the target, which the first mount shows
		}
		targets = append(targets, resolved)
	}
	return targets, nil
}

// projectDir returns the directory to share, and its physical path: the
// nearest ancestor of cwd that contains a .git, below $HOME and its ancestors,
// or else cwd itself. It refuses one that contains $HOME, also through
// symlinks.
func projectDir(cwd string) (project, physical string, err error) {
	home := filepath.Clean(os.Getenv("HOME"))
	project = cwd
	for dir := filepath.Clean(cwd); !within(home, dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir + "/.git"); err == nil {
			project = dir
			break
		}
	}
	if physical, _, err = physicalPath(project); err != nil {
		return "", "", err
	}
	physicalHome, _, err := physicalPath(home)
	if err != nil {
		return "", "", err
	}
	if within(home, project) || within(physicalHome, physical) {
		return "", "", fmt.Errorf("refusing to share %s, which contains $HOME; use --no-cwd", cwd)
	}
	return project, physical, nil
}

func dockerSocket() (string, error) {
	socket, err := filepath.EvalSymlinks("/run/docker.sock")
	if err != nil {
		return "", fmt.Errorf("--docker: %w", err)
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Type() != fs.ModeSocket {
		return "", fmt.Errorf("--docker: %s is not a socket", socket)
	}
	return socket, nil
}

// heldInPlace fails if a process of the user's could replace path, by changing a
// directory above it.
func heldInPlace(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if changeable(dir) {
			return fmt.Errorf("a process of yours could replace it in %s", dir)
		}
		if dir == "/" {
			return nil
		}
	}
}

// fixed reports whether no process of the user's could change the file at
// path, nor replace it or a symlink on the way to it.
func fixed(path string) bool {
	physical, links, err := physicalPath(path)
	if err != nil || changeable(physical) {
		return false
	}
	for _, p := range append(links, physical) {
		if heldInPlace(p) != nil {
			return false
		}
	}
	return true
}

// changeable reports whether a process of the user's could change path, which
// the user can write or, as its owner, make writable.
func changeable(path string) bool {
	var st syscall.Stat_t
	return syscall.Stat(path, &st) != nil || int(st.Uid) == os.Getuid() || syscall.Access(path, wOK) == nil
}

func openPath(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, oPath|syscall.O_CLOEXEC|flags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// bwrap resolves this same path when mounting fd.
func descriptorPath(fd int) (string, error) {
	path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err == nil && !filepath.IsAbs(path) {
		err = fmt.Errorf("descriptor %d is %s, not a path", fd, path)
	}
	return path, err
}

// dataFile returns an unnamed file with data, for bwrap's --ro-bind-data.
func dataFile(name string, data []byte) (*os.File, error) {
	const oTmpfile = 0o20000000 | syscall.O_DIRECTORY // O_TMPFILE, missing from syscall
	fd, err := syscall.Open(runtimeRoot(), oTmpfile|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, &fs.PathError{Op: "create", Path: runtimeRoot(), Err: err})
	}
	f := os.NewFile(uintptr(fd), name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Resolve symlinks before the final ".." and preserve the remaining names.
func absolutePath(path string) (string, error) {
	if _, err := os.Stat(path); err != nil { // first, as resolving drops what precedes a ..
		return "", err
	}
	i := strings.LastIndex("/"+path+"/", "/../")
	if i < 0 {
		return filepath.Abs(path)
	}
	dir, _, err := physicalPath(path[:i+2])
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, path[i+2:]), nil
}

func shownSymlink(mounts []mount, path string) (string, bool) {
	m := covering(mounts, path)
	switch {
	case m == nil:
	case m.kind == symlinkMount && m.target == path:
		return m.source, true
	case m.kind == bindMount || m.kind == roBindMount:
		rel, _ := filepath.Rel(m.target, path)
		link, err := os.Readlink(filepath.Join(m.physical, rel))
		return link, err == nil
	}
	return "", false
}

// Resolve symlinks in path order and record the links visited. Keep missing
// components and reject dangling symlinks whose targets could appear later.
func physicalPath(path string) (resolved string, links []string, err error) {
	return resolvePath(path, func(path string) (string, bool, error) {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&fs.ModeSymlink == 0 {
			return "", false, nil
		} else if err != nil {
			return "", false, err
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return "", false, fmt.Errorf("%s is a dangling symlink", path)
		} else if err != nil {
			return "", false, err
		}
		link, err := os.Readlink(path)
		return link, err == nil, err
	})
}

// The symlink lookup can read host paths or the view from planned mounts.
func resolvePath(path string, readlink func(string) (string, bool, error)) (resolved string, links []string, err error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", nil, err
		}
		path = wd + "/" + path
	}
	resolved = "/"
	for path != "" {
		var name string
		name, path, _ = strings.Cut(path, "/")
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, name)
		target, isLink, err := readlink(next)
		if err != nil {
			return "", nil, err
		} else if !isLink {
			resolved = next
			continue
		}
		if links = append(links, next); len(links) > 255 {
			return "", nil, fmt.Errorf("%s: too many levels of symbolic links", next)
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		path = target + "/" + path
	}
	return resolved, links, nil
}

// within reports whether path is dir or inside it, or whether they cannot be
// compared.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err != nil || rel != ".." && !strings.HasPrefix(rel, "../")
}
