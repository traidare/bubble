package main

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var networkModes = []string{"internet", "host", "none"}

// ipv4Net is an IPv4 network, or address, as --allow-net takes it.
type ipv4Net struct{ netip.Prefix }

func (n *ipv4Net) UnmarshalText(text []byte) error {
	prefix, err := netip.ParsePrefix(string(text))
	if err != nil {
		if addr, addrErr := netip.ParseAddr(string(text)); addrErr == nil {
			prefix, err = addr.Prefix(addr.BitLen())
		}
	}
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("%q is not an IPv4 address or CIDR", text)
	}
	n.Prefix = prefix.Masked()
	return nil
}

// portRange is PORT or PORT-PORT, as --host-port takes it.
type portRange struct{ low, high uint64 }

func (r *portRange) UnmarshalText(text []byte) error {
	first, last, isRange := strings.Cut(string(text), "-")
	low, err1 := strconv.ParseUint(first, 10, 16)
	high, err2 := low, error(nil)
	if isRange {
		high, err2 = strconv.ParseUint(last, 10, 16)
	}
	if err1 != nil || err2 != nil || low == 0 || high < low {
		return fmt.Errorf("%q: expected PORT or PORT-PORT between 1 and 65535", text)
	}
	*r = portRange{low, high}
	return nil
}

// The sandbox's side of pasta's network: its address, the gateway, and the
// address where pasta answers DNS for the host's nameserver.
const (
	sandboxAddress = "10.0.2.1/24"
	sandboxGateway = "10.0.2.2"
	sandboxDNS     = "10.0.2.3"
)

// nonGlobal lists the IPv4 networks that aren't the internet: the host, the
// LAN, carrier-grade NAT (which also holds VPNs such as NetBird), link-local
// addresses such as cloud metadata, and reserved ones.
var nonGlobal = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/3"),
}

// network is the sandbox's network for the mode of --net. For internet, pasta
// connects the supervisor's network namespace, whose rules nftRuleset gives.
type network struct {
	mode       string
	nameserver netip.Addr // the host's, to which pasta forwards DNS
	resolvConf []byte
	allow      []netip.Prefix
	blocked    []netip.Prefix
	hostPorts  []string
}

func planNetwork(cfg *Config, o *options) (*network, error) {
	n := &network{mode: cmp.Or(o.net, cfg.Network.Mode)}
	if n.mode != "internet" {
		return n, nil
	}
	for _, network := range cfg.Network.Allow {
		n.allow = append(n.allow, network.Prefix)
	}
	n.allow = append(n.allow, o.allowNet...)
	n.hostPorts = mergePorts(slices.Concat(cfg.Network.HostPorts, o.hostPorts))
	host, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil, fmt.Errorf("DNS: %w", err)
	}
	if n.nameserver, n.resolvConf, err = sandboxResolvConf(host); err != nil {
		return nil, err
	}
	subnets, err := hostSubnets()
	if err != nil {
		return nil, fmt.Errorf("list the host's addresses: %w", err)
	}
	n.blocked = slices.Concat(nonGlobal, subnets)
	return n, nil
}

// mergePorts sorts ranges, and merges those that overlap or adjoin, as pasta
// refuses to forward a port twice.
func mergePorts(ranges []portRange) []string {
	slices.SortFunc(ranges, func(a, b portRange) int { return cmp.Compare(a.low, b.low) })
	var merged []string
	for i := 0; i < len(ranges); {
		low, high := ranges[i].low, ranges[i].high
		for i++; i < len(ranges) && ranges[i].low <= high+1; i++ {
			high = max(high, ranges[i].high)
		}
		if low == high {
			merged = append(merged, strconv.FormatUint(low, 10))
		} else {
			merged = append(merged, fmt.Sprintf("%d-%d", low, high))
		}
	}
	return merged
}

// sandboxResolvConf returns the host's first IPv4 nameserver, and the
// sandbox's resolv.conf, which sends queries to pasta for it and keeps the
// host's search domains and options.
func sandboxResolvConf(host []byte) (netip.Addr, []byte, error) {
	var nameserver netip.Addr
	var b strings.Builder
	b.WriteString("nameserver " + sandboxDNS + "\n")
	for line := range strings.Lines(string(host)) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			if addr, err := netip.ParseAddr(fields[1]); err == nil && addr.Unmap().Is4() && !nameserver.IsValid() {
				nameserver = addr.Unmap()
			}
		case "search", "domain", "options":
			b.WriteString(strings.Join(fields, " ") + "\n")
		}
	}
	if !nameserver.IsValid() {
		return netip.Addr{}, nil, errors.New("DNS: /etc/resolv.conf lists no IPv4 nameserver; use --net host")
	}
	return nameserver, []byte(b.String()), nil
}

// hostSubnets returns the IPv4 networks of the host's addresses, through which
// pasta would reach the host itself and its neighbours.
func hostSubnets() ([]netip.Prefix, error) {
	data, err := syscall.NetlinkRIB(syscall.RTM_GETADDR, syscall.AF_INET)
	if err != nil {
		return nil, err
	}
	messages, err := syscall.ParseNetlinkMessage(data)
	if err != nil {
		return nil, err
	}
	var prefixes []netip.Prefix
	for _, m := range messages {
		if m.Header.Type != syscall.RTM_NEWADDR || len(m.Data) < syscall.SizeofIfAddrmsg {
			continue
		}
		bits := int((*syscall.IfAddrmsg)(unsafe.Pointer(&m.Data[0])).Prefixlen)
		attrs, err := syscall.ParseNetlinkRouteAttr(&m)
		if err != nil {
			return nil, err
		}
		for _, attr := range attrs {
			if attr.Attr.Type != syscall.IFA_ADDRESS && attr.Attr.Type != syscall.IFA_LOCAL {
				continue
			}
			if addr, ok := netip.AddrFromSlice(attr.Value); ok && addr.Is4() {
				prefix, err := addr.Prefix(bits)
				if err != nil {
					return nil, err
				}
				prefixes = append(prefixes, prefix)
			}
		}
	}
	return prefixes, nil
}

// nftRuleset blocks the non-global networks except allowed ones, keeping DNS
// through pasta, and IPv6, which pasta doesn't route with -4. A TCP reset fails
// connections at once, whereas the kernel only reports an ICMP error that
// arrives during connect() after retransmitting the SYN. auto-merge lets the
// sets' networks overlap.
func (n *network) nftRuleset() string {
	var b strings.Builder
	b.WriteString("table inet bubble {\n")
	set := func(name string, prefixes []netip.Prefix) {
		fmt.Fprintf(&b, "\tset %s {\n\t\ttype ipv4_addr; flags interval; auto-merge;\n\t\telements = { %s }\n\t}\n", name, joinPrefixes(prefixes))
	}
	set("blocked", n.blocked)
	if len(n.allow) > 0 {
		set("allowed", n.allow)
	}
	b.WriteString("\tchain output {\n\t\ttype filter hook output priority filter; policy accept;\n")
	b.WriteString("\t\toifname \"lo\" accept\n")
	fmt.Fprintf(&b, "\t\tip daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", sandboxDNS)
	if len(n.allow) > 0 {
		b.WriteString("\t\tip daddr @allowed accept\n")
	}
	b.WriteString("\t\tip daddr @blocked meta l4proto tcp reject with tcp reset\n")
	b.WriteString("\t\tip daddr @blocked reject with icmp admin-prohibited\n")
	b.WriteString("\t\tmeta nfproto ipv6 meta l4proto tcp reject with tcp reset\n")
	b.WriteString("\t\tmeta nfproto ipv6 reject with icmpv6 admin-prohibited\n\t}\n}\n")
	return b.String()
}

func joinPrefixes(prefixes []netip.Prefix) string {
	parts := make([]string, len(prefixes))
	for i, prefix := range prefixes {
		parts[i] = prefix.String()
	}
	return strings.Join(parts, ", ")
}

// pastaArgs connect the supervisor's network namespace, without forwarding
// ports into it, nor mapping the host's loopback or the sandbox's own address
// to the host. -T forwards the host ports from the sandbox's loopback.
func (n *network) pastaArgs() []string {
	return []string{
		"--config-net", "--quiet", "-4",
		"-I", "eth0", "-a", sandboxAddress, "-g", sandboxGateway,
		"--map-host-loopback", "none", "--map-guest-addr", "none",
		"--dns-forward", sandboxDNS, "--dns-host", n.nameserver.String(),
		"-t", "none", "-u", "none", "-T", cmp.Or(strings.Join(n.hostPorts, ","), "none"), "-U", "none",
	}
}

// attachPasta connects the network namespace of process pid. pasta exits once
// that process does.
func attachPasta(pasta string, args []string, pid int) error {
	attach := exec.Command(pasta, append(slices.Clone(args), strconv.Itoa(pid))...)
	attach.Stdout, attach.Stderr = os.Stderr, os.Stderr
	if err := attach.Run(); err != nil {
		return fmt.Errorf("pasta: %v", err) // not %w: pasta's exit status is not the command's
	}
	return nil
}

// pastaRunsAsNobody reports whether pasta switches to nobody, which can't join
// the sandbox's namespaces. It does if started as root in the initial user
// namespace, which maps every ID to itself.
func pastaRunsAsNobody(euid int, uidMap []byte) bool {
	return euid == 0 && slices.Equal(strings.Fields(string(uidMap)), []string{"0", "0", "4294967295"})
}

// newNamespaces starts the supervisor in new user and network namespaces, as
// the same user, with CAP_NET_ADMIN to load its nftables rules.
func newNamespaces(attr *syscall.SysProcAttr) {
	const capNetAdmin = 12
	uid, gid := os.Getuid(), os.Getgid()
	attr.Cloneflags = syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET
	attr.UidMappings = []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}}
	attr.GidMappings = []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}}
	attr.AmbientCaps = []uintptr{capNetAdmin}
}
