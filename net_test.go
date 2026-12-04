package main

import (
	"net/netip"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func prefixes(cidrs ...string) []netip.Prefix {
	var result []netip.Prefix
	for _, cidr := range cidrs {
		result = append(result, netip.MustParsePrefix(cidr))
	}
	return result
}

func TestSandboxResolvConf(t *testing.T) {
	host := "# nameserver 1.1.1.1\nnameserver fd00::1\nnameserver ::ffff:192.0.2.53\nnameserver 127.0.0.53\n" +
		"search lan example.com\noptions edns0 trust-ad\ndomain lan\nsortlist 10.0.0.0\nnameserver\n"
	nameserver, conf, err := sandboxResolvConf([]byte(host))
	want := "nameserver 10.0.2.3\nsearch lan example.com\noptions edns0 trust-ad\ndomain lan\n"
	if err != nil || nameserver != netip.MustParseAddr("192.0.2.53") || string(conf) != want {
		t.Errorf("sandboxResolvConf = %s, %q, %v", nameserver, conf, err)
	}
	for _, host := range []string{"", "nameserver fd00::1\n", "# nameserver 1.1.1.1\n"} {
		if _, _, err := sandboxResolvConf([]byte(host)); err == nil || !strings.Contains(err.Error(), "no IPv4 nameserver") {
			t.Errorf("%q: %v", host, err)
		}
	}
}

func TestNftRuleset(t *testing.T) {
	// Overlapping networks, which nft merges.
	n := &network{blocked: slices.Concat(nonGlobal, prefixes("10.1.0.0/16")), allow: prefixes("192.168.1.50/32", "192.168.1.0/24")}
	rules := n.nftRuleset()
	for _, want := range []string{
		"\t\ttype ipv4_addr; flags interval; auto-merge;\n\t\telements = { 0.0.0.0/8, 10.0.0.0/8, ",
		"\t\toifname \"lo\" accept\n\t\tip daddr 10.0.2.3 meta l4proto { tcp, udp } th dport 53 accept\n" +
			"\t\tip daddr @allowed accept\n\t\tip daddr @blocked meta l4proto tcp reject with tcp reset\n" +
			"\t\tip daddr @blocked reject with icmp admin-prohibited\n" +
			"\t\tmeta nfproto ipv6 meta l4proto tcp reject with tcp reset\n" +
			"\t\tmeta nfproto ipv6 reject with icmpv6 admin-prohibited\n",
		"\t\telements = { 192.168.1.50/32, 192.168.1.0/24 }\n",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, rules)
		}
	}
	withoutAllow := (&network{blocked: n.blocked}).nftRuleset()
	if strings.Contains(withoutAllow, "allowed") {
		t.Errorf("ruleset without exceptions:\n%s", withoutAllow)
	}

	// nft checks the rules in a network namespace of its own.
	nft, err := exec.LookPath("nft")
	if err != nil {
		t.Skip("nft is missing")
	}
	if err := exec.Command("unshare", "-rn", "true").Run(); err != nil {
		t.Skipf("unshare -rn: %v", err)
	}
	for _, rules := range []string{rules, withoutAllow} {
		cmd := exec.Command("unshare", "-rn", nft, "-c", "-f", "-")
		cmd.Stdin = strings.NewReader(rules)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("nft -c: %v\n%s\n%s", err, out, rules)
		}
	}
}

func TestPastaArgs(t *testing.T) {
	n := &network{nameserver: netip.MustParseAddr("127.0.0.53"), hostPorts: []string{"8384", "9000-9001"}}
	want := "--config-net --quiet -4 -I eth0 -a 10.0.2.1/24 -g 10.0.2.2 --map-host-loopback none --map-guest-addr none " +
		"--dns-forward 10.0.2.3 --dns-host 127.0.0.53 -t none -u none -T 8384,9000-9001 -U none"
	if got := shellJoin(n.pastaArgs()); got != want {
		t.Errorf("pastaArgs = %s, want %s", got, want)
	}
	n.hostPorts = nil
	if got := shellJoin(n.pastaArgs()); !strings.Contains(got, " -T none ") {
		t.Errorf("pastaArgs without host ports = %s", got)
	}
}

func TestPastaRunsAsNobody(t *testing.T) {
	full := []byte("         0          0 4294967295\n")
	for _, tc := range []struct {
		euid   int
		uidMap []byte
		want   bool
	}{
		{0, full, true},
		{1000, full, false},
		{0, []byte("0 1000 1\n"), false},
	} {
		if got := pastaRunsAsNobody(tc.euid, tc.uidMap); got != tc.want {
			t.Errorf("pastaRunsAsNobody(%d, %q) = %v", tc.euid, tc.uidMap, got)
		}
	}
}

func TestPlanNetwork(t *testing.T) {
	cfg := &Config{}
	cfg.Network.Mode = "internet"
	cfg.Network.Allow = []ipv4Net{{netip.MustParsePrefix("192.168.1.0/24")}}
	cfg.Network.HostPorts = []portRange{{80, 80}}
	o := &options{allowNet: prefixes("10.1.1.1/32", "192.168.1.5/32"), hostPorts: []portRange{{81, 81}}}
	for _, mode := range []string{"none", "host"} {
		o.net = mode
		if n, err := planNetwork(cfg, o); err != nil || !reflect.DeepEqual(n, &network{mode: mode}) {
			t.Errorf("--net %s: %+v, %v", mode, n, err)
		}
	}
	o.net = ""
	host, err := os.ReadFile("/etc/resolv.conf")
	if err == nil {
		_, _, err = sandboxResolvConf(host)
	}
	if err != nil {
		t.Skipf("no IPv4 nameserver: %v", err)
	}
	n, err := planNetwork(cfg, o)
	if err != nil {
		t.Fatal(err)
	}
	if n.mode != "internet" || !reflect.DeepEqual(n.allow, prefixes("192.168.1.0/24", "10.1.1.1/32", "192.168.1.5/32")) ||
		!reflect.DeepEqual(n.hostPorts, []string{"80-81"}) || !strings.HasPrefix(string(n.resolvConf), "nameserver 10.0.2.3\n") {
		t.Errorf("--net internet: %+v", n)
	}
	if !reflect.DeepEqual(n.blocked[:len(nonGlobal)], nonGlobal) {
		t.Errorf("blocks %v", n.blocked)
	}
}

func TestMergePorts(t *testing.T) {
	got := mergePorts([]portRange{{8384, 8384}, {9000, 9010}, {22, 22}, {8384, 8384}, {9005, 9020}, {9021, 9021}, {8000, 8100}})
	if want := []string{"22", "8000-8100", "8384", "9000-9021"}; !reflect.DeepEqual(got, want) {
		t.Errorf("mergePorts = %v, want %v", got, want)
	}
}
