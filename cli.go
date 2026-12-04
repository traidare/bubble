package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
)

const usageHeader = `Usage:
  bubble [OPTIONS] -- COMMAND [ARGS...]  run COMMAND in the sandbox
  bubble grants                          edit this project's grants
  bubble ls                              list sessions
  bubble attach [ID]                     attach to a session (Ctrl-\ to detach)
  bubble stop ID                         end a session
`

var errMissingCommand = errors.New("a command is required after --; see bubble --help")

type options struct {
	mounts    []mount
	docker    bool
	env       []string
	net       string
	allowNet  []netip.Prefix
	hostPorts []portRange
	profile   string

	noCwd   bool
	session *bool // nil: automatic
	dryRun  bool
	help    bool
	command []string
}

type optionSpec struct {
	flags   []string
	value   string // value label in help, or empty for a switch
	help    string
	cliOnly bool
}

var optionSpecs = []optionSpec{
	{flags: []string{"-r"}, value: "PATH", help: "mount PATH read-only"},
	{flags: []string{"-w"}, value: "PATH", help: "mount PATH writable"},
	{flags: []string{"--device"}, value: "PATH", help: "mount a device at the same path"},
	{flags: []string{"--kvm"}, help: "same as --device /dev/kvm"},
	{flags: []string{"--docker"}, help: "mount the host's Docker socket (unconfined)"},
	{flags: []string{"--env"}, value: "NAME", help: "pass the environment variable NAME"},
	{flags: []string{"--net"}, value: "MODE", help: "internet (default), host or none"},
	{flags: []string{"--allow-net"}, value: "CIDR", help: "let --net internet reach a blocked IPv4 network"},
	{flags: []string{"--host-port"}, value: "PORT[-PORT]", help: "reach TCP ports on the host's loopback"},
	{flags: []string{"--profile"}, value: "NAME", help: "use a configured profile"},
	{flags: []string{"--no-cwd"}, help: "don't share the current project", cliOnly: true},
	{flags: []string{"--session", "--no-session"}, help: "force or prevent a detachable tmux session", cliOnly: true},
	{flags: []string{"--dry-run"}, help: "print the commands without running them", cliOnly: true},
	{flags: []string{"-h", "--help"}, help: "show this help", cliOnly: true},
}

func lookupOption(name string) (optionSpec, bool) {
	for _, spec := range optionSpecs {
		if slices.Contains(spec.flags, name) {
			return spec, true
		}
	}
	return optionSpec{}, false
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, usageHeader)
	for _, section := range []struct {
		title   string
		cliOnly bool
	}{
		{title: "Options, which grants files may also contain:"},
		{title: "Command-line options:", cliOnly: true},
	} {
		fmt.Fprintln(w, "\n"+section.title)
		for _, spec := range optionSpecs {
			if spec.cliOnly != section.cliOnly {
				continue
			}
			label := strings.Join(spec.flags, ", ")
			if spec.value != "" {
				label += " " + spec.value
			}
			fmt.Fprintf(w, "  %-23s  %s\n", label, spec.help)
		}
	}
}

func parseCommandLine(args []string, cwd string) (*options, error) {
	o := &options{}
	for len(args) > 0 {
		name := args[0]
		args = args[1:]
		spec, known := lookupOption(name)
		switch {
		case name == "--":
			if len(args) == 0 || args[0] == "" {
				return nil, errMissingCommand
			}
			o.command = args
			return o, nil
		case !known && strings.HasPrefix(name, "-"):
			return nil, fmt.Errorf("unknown option %s; see bubble --help", name)
		case !known:
			return nil, fmt.Errorf("unknown command %q; separate the sandboxed command with --", name)
		}
		value := ""
		if spec.value != "" {
			// An empty value, such as an unset variable's, would name cwd.
			if len(args) == 0 || args[0] == "--" || args[0] == "" {
				return nil, fmt.Errorf("%s requires a value", name)
			}
			value, args = args[0], args[1:]
		}
		if err := o.set(name, value, "command line", cwd, false); err != nil {
			return nil, err
		}
		if o.help {
			return o, nil
		}
	}
	return nil, errMissingCommand
}

func parseGrants(text, file, dir string) (*options, error) {
	o := &options{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value := line, ""
		if j := strings.IndexAny(line, " \t"); j >= 0 {
			name, value = line[:j], strings.TrimSpace(line[j+1:])
		}
		var err error
		switch spec, known := lookupOption(name); {
		case !known:
			err = fmt.Errorf("unknown option %q", name)
		case spec.cliOnly:
			err = fmt.Errorf("%s is a command-line option", name)
		case spec.value != "" && value == "":
			err = fmt.Errorf("%s requires a value", name)
		case spec.value == "" && value != "":
			err = fmt.Errorf("%s takes no value", name)
		default:
			err = o.set(name, value, "grants", dir, true)
		}
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", file, i+1, err)
		}
	}
	return o, nil
}

func (o *options) set(name, value, origin, dir string, strict bool) error {
	switch name {
	case "-r", "-w", "--device":
		path := value
		if !filepath.IsAbs(path) {
			path = dir + "/" + path // unnormalized, as the kernel applies .. after symlinks
		}
		kind := map[string]mountKind{"-r": roBindMount, "-w": bindMount, "--device": devBindMount}[name]
		o.mounts = append(o.mounts, mount{kind: kind, source: path, origin: origin, strict: strict})
	case "--kvm":
		o.mounts = append(o.mounts, mount{kind: devBindMount, source: "/dev/kvm", origin: origin})
	case "--docker":
		o.docker = true
	case "--env":
		if !envNamePattern.MatchString(value) {
			return fmt.Errorf("--env %q is not a variable name", value)
		}
		o.env = append(o.env, value)
	case "--net":
		if !slices.Contains(networkModes, value) {
			return fmt.Errorf("--net %q: expected internet, host or none", value)
		}
		o.net = value
	case "--allow-net":
		var network ipv4Net
		if err := network.UnmarshalText([]byte(value)); err != nil {
			return fmt.Errorf("--allow-net: %w", err)
		}
		o.allowNet = append(o.allowNet, network.Prefix)
	case "--host-port":
		var ports portRange
		if err := ports.UnmarshalText([]byte(value)); err != nil {
			return fmt.Errorf("--host-port: %w", err)
		}
		o.hostPorts = append(o.hostPorts, ports)
	case "--profile":
		o.profile = value
	case "--no-cwd":
		o.noCwd = true
	case "--session", "--no-session":
		session := name == "--session"
		o.session = &session
	case "--dry-run":
		o.dryRun = true
	case "-h", "--help":
		o.help = true
	}
	return nil
}

// merge returns the grants followed by the command-line options, which take
// precedence.
func merge(grants, cli *options) *options {
	if grants == nil {
		return cli
	}
	o := *cli
	o.mounts = slices.Concat(grants.mounts, cli.mounts)
	o.docker = grants.docker || cli.docker
	o.env = slices.Concat(grants.env, cli.env)
	o.allowNet = slices.Concat(grants.allowNet, cli.allowNet)
	o.hostPorts = slices.Concat(grants.hostPorts, cli.hostPorts)
	o.net = cmp.Or(o.net, grants.net)
	o.profile = cmp.Or(o.profile, grants.profile)
	return &o
}
