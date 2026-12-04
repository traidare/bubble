package main

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

func TestParseCommandLine(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		args []string
		want *options
		err  string
	}{
		{[]string{"--", "claude", "-w", "x", "--"}, &options{command: []string{"claude", "-w", "x", "--"}}, ""},
		{[]string{"-w", "rel/../x", "-r", "/abs", "--device", "/dev/dri", "--kvm", "--", "true"}, &options{
			mounts: []mount{
				{kind: bindMount, source: "/cwd/rel/../x", origin: "command line"},
				{kind: roBindMount, source: "/abs", origin: "command line"},
				{kind: devBindMount, source: "/dev/dri", origin: "command line"},
				{kind: devBindMount, source: "/dev/kvm", origin: "command line"},
			},
			command: []string{"true"},
		}, ""},
		{[]string{
			"--docker", "--env", "FOO_1", "--net", "host", "--allow-net", "192.168.1.5", "--allow-net", "10.1.2.3/8",
			"--host-port", "8384", "--host-port", "9000-9001", "--profile", "1", "--", "true",
		}, &options{
			docker: true, env: []string{"FOO_1"}, net: "host",
			allowNet:  []netip.Prefix{netip.MustParsePrefix("192.168.1.5/32"), netip.MustParsePrefix("10.0.0.0/8")},
			hostPorts: []portRange{{8384, 8384}, {9000, 9001}}, profile: "1", command: []string{"true"},
		}, ""},
		{[]string{"--no-cwd", "--session", "--dry-run", "--", "true"}, &options{noCwd: true, session: &yes, dryRun: true, command: []string{"true"}}, ""},
		{[]string{"--session", "--no-session", "--", "true"}, &options{session: &no, command: []string{"true"}}, ""},
		{[]string{"--help", "--bogus"}, &options{help: true}, ""},
		{[]string{"-h"}, &options{help: true}, ""},
		{nil, nil, "a command is required"},
		{[]string{"-w", "x"}, nil, "a command is required"},
		{[]string{"--"}, nil, "a command is required"},
		{[]string{"--", ""}, nil, "a command is required"},
		{[]string{"-w"}, nil, "-w requires a value"},
		{[]string{"-w", "--", "true"}, nil, "-w requires a value"},
		{[]string{"--no-cwd", "-w", "", "--", "true"}, nil, "-w requires a value"},
		{[]string{"--profile", "", "--", "true"}, nil, "--profile requires a value"},
		{[]string{"--bogus", "--", "true"}, nil, "unknown option --bogus"},
		{[]string{"claude"}, nil, `unknown command "claude"`},
		{[]string{"--env", "1X", "--", "true"}, nil, "not a variable name"},
		{[]string{"--env", "A=B", "--", "true"}, nil, "not a variable name"},
		{[]string{"--net", "lan", "--", "true"}, nil, `--net "lan"`},
		{[]string{"--allow-net", "::1", "--", "true"}, nil, "not an IPv4 address"},
		{[]string{"--allow-net", "::ffff:10.0.0.1", "--", "true"}, nil, "not an IPv4 address"},
		{[]string{"--allow-net", "10.0.0.0/33", "--", "true"}, nil, "not an IPv4 address"},
		{[]string{"--host-port", "0", "--", "true"}, nil, "between 1 and 65535"},
		{[]string{"--host-port", "65536", "--", "true"}, nil, "between 1 and 65535"},
		{[]string{"--host-port", "9001-9000", "--", "true"}, nil, "between 1 and 65535"},
		{[]string{"--host-port", "80-", "--", "true"}, nil, "between 1 and 65535"},
		{[]string{"--host-port", "http", "--", "true"}, nil, "between 1 and 65535"},
	} {
		got, err := parseCommandLine(tc.args, "/cwd")
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: error %v, want %q", tc.args, err, tc.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q = %+v, %v; want %+v", tc.args, got, err, tc.want)
		}
	}
}

func TestParseGrants(t *testing.T) {
	text := "# comment\n\n-w ../other\n  -r  /abs path  \n-w\tdir\n--kvm\n--docker\n--env TOKEN\n" +
		"--net none\n--allow-net 192.168.1.50/32\n--host-port 8384\n--profile 1\n"
	got, err := parseGrants(text, "p.conf", "/project")
	want := &options{
		mounts: []mount{
			{kind: bindMount, source: "/project/../other", origin: "grants", strict: true},
			{kind: roBindMount, source: "/abs path", origin: "grants", strict: true},
			{kind: bindMount, source: "/project/dir", origin: "grants", strict: true},
			{kind: devBindMount, source: "/dev/kvm", origin: "grants"},
		},
		docker: true, env: []string{"TOKEN"}, net: "none",
		allowNet: []netip.Prefix{netip.MustParsePrefix("192.168.1.50/32")}, hostPorts: []portRange{{8384, 8384}}, profile: "1",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("parseGrants = %+v, %v; want %+v", got, err, want)
	}
	for _, tc := range []struct{ text, err string }{
		{"-w\n", "p.conf:1: -w requires a value"},
		{"# x\n\n--kvm yes\n", "p.conf:3: --kvm takes no value"},
		{"--dry-run\n", "--dry-run is a command-line option"},
		{"--no-session\n", "--no-session is a command-line option"},
		{"-x foo\n", `unknown option "-x"`},
		{"--env 1X\n", "not a variable name"},
		{"--host-port 0\n", "--host-port"},
	} {
		if _, err := parseGrants(tc.text, "p.conf", "/project"); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: error %v, want %q", tc.text, err, tc.err)
		}
	}
}

func TestMerge(t *testing.T) {
	grants := &options{
		mounts: []mount{{kind: bindMount, source: "/g"}}, docker: true, env: []string{"G"}, net: "host",
		allowNet: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, hostPorts: []portRange{{1, 1}}, profile: "g",
	}
	cli := &options{
		mounts: []mount{{kind: roBindMount, source: "/c"}}, env: []string{"C"},
		allowNet: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}, hostPorts: []portRange{{2, 2}},
		dryRun: true, command: []string{"x"},
	}
	want := &options{
		mounts: []mount{{kind: bindMount, source: "/g"}, {kind: roBindMount, source: "/c"}}, docker: true, env: []string{"G", "C"}, net: "host",
		allowNet:  []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.168.0.0/16")},
		hostPorts: []portRange{{1, 1}, {2, 2}}, profile: "g", dryRun: true, command: []string{"x"},
	}
	if got := merge(grants, cli); !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %+v, want %+v", got, want)
	}
	cli.net, cli.profile = "none", "c"
	if got := merge(grants, cli); got.net != "none" || got.profile != "c" {
		t.Errorf("the command line doesn't take precedence: %+v", got)
	}
	if len(cli.mounts) != 1 || len(grants.mounts) != 1 {
		t.Errorf("merge changed its arguments")
	}
	if got := merge(nil, cli); got != cli {
		t.Errorf("merge without grants = %+v", got)
	}
}
