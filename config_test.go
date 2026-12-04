package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadConfigDefaults(t *testing.T) {
	base := testEnv(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ID != "bubble" || cfg.Home != base+"/home/.var/app/internal.bubble.bubble" || cfg.Network.Mode != "internet" ||
		!reflect.DeepEqual(cfg.Env.Allow, defaultEnvAllow) || cfg.Session.DefaultFor != nil {
		t.Errorf("defaults: %+v", cfg)
	}
	t.Setenv("HOME", "relative")
	if _, err := loadConfig(); err == nil {
		t.Errorf("accepted a relative $HOME")
	}
}

func TestLoadConfig(t *testing.T) {
	base := testEnv(t)
	path := filepath.Join(base, "config.json")
	t.Setenv("BUBBLE_CONFIG", path)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{
		"id": "llms", "home": "/h", "env": {"allow": ["PATH", "LC_*"], "set": {"A": "1"}},
		"mounts": [{"source": "/s", "mode": "ro"}, {"source": "/g", "target": "/bin/git", "resolveTarget": true, "mode": "ro"}],
		"profiles": {"1": {"mounts": [{"source": "/p", "target": "/q", "mode": "rw"}], "env": {"B": "2"}}},
		"defaultProfile": "1",
		"network": {"mode": "host", "allow": ["192.168.1.1"], "hostPorts": ["80", "8000-8100"]},
		"session": {"defaultFor": ["claude"], "tmux": "/bin/tmux"}
	}`)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ID != "llms" || cfg.Home != "/h" || cfg.Env.Set["A"] != "1" || !cfg.Mounts[1].ResolveTarget ||
		cfg.Profiles["1"].Mounts[0].Target != "/q" || cfg.DefaultProfile != "1" ||
		cfg.Network.Mode != "host" || cfg.Network.Allow[0].String() != "192.168.1.1/32" || cfg.Network.HostPorts[1] != (portRange{8000, 8100}) ||
		!reflect.DeepEqual(cfg.Session.DefaultFor, []string{"claude"}) {
		t.Errorf("loaded %+v", cfg)
	}

	for _, tc := range []struct{ json, err string }{
		{`not json`, "invalid character"},
		{`{"bogus": 1}`, `unknown field "bogus"`},
		{`{"id": "../x"}`, `id "../x"`},
		{`{"home": "rel"}`, "must be absolute"},
		{`{"env": {"allow": ["A-B"]}}`, "env.allow"},
		{`{"env": {"set": {"1A": "x"}}}`, "env.set"},
		{`{"env": {"set": {"A": "x\u0000--bind"}}}`, "env.set: A contains a NUL"},
		{`{"mounts": [{"source": "rel", "mode": "ro"}]}`, "must be absolute"},
		{`{"mounts": [{"source": "/s", "target": "rel", "mode": "ro"}]}`, "must be absolute"},
		{`{"mounts": [{"source": "/s", "mode": "rx"}]}`, `mode "rx"`},
		{`{"profiles": {"1": {"mounts": [{"source": "/s"}]}}}`, "profiles.1.mounts"},
		{`{"profiles": {"1": {"env": {"A B": ""}}}}`, "profiles.1.env"},
		{`{"profiles": {"1": {"env": {"A": "\u0000"}}}}`, "profiles.1.env: A contains a NUL"},
		{`{"defaultProfile": "1"}`, "not in profiles"},
		{`{"network": {"mode": "lan"}}`, "network.mode"},
		{`{"network": {"allow": ["fe80::/10"]}}`, "not an IPv4 address"},
		{`{"network": {"hostPorts": ["0"]}}`, "PORT-PORT"},
		{`{"network": {"allow": [null]}}`, "can't contain null"},
		{`{"network": {"hostPorts": [null]}}`, "can't contain null"},
		{`{"session": {"tmux": "tmux"}}`, "session.tmux"},
		{`{} x`, "after the object"},
		{`{} {}`, "after the object"},
	} {
		write(tc.json)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.err) || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: error %v, want %q", tc.json, err, tc.err)
		}
	}
	t.Setenv("BUBBLE_CONFIG", filepath.Join(base, "missing.json"))
	if _, err := loadConfig(); err == nil {
		t.Errorf("accepted a missing configuration")
	}
}
