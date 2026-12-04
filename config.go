package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Config is the JSON file that BUBBLE_CONFIG names.
type Config struct {
	ID   string `json:"id"`
	Home string `json:"home"`
	Env  struct {
		Allow []string          `json:"allow"`
		Set   map[string]string `json:"set"`
	} `json:"env"`
	Mounts         []ConfigMount      `json:"mounts"`
	Profiles       map[string]Profile `json:"profiles"`
	DefaultProfile string             `json:"defaultProfile"`
	Network        struct {
		Mode      string      `json:"mode"`
		Allow     []ipv4Net   `json:"allow"`
		HostPorts []portRange `json:"hostPorts"`
	} `json:"network"`
	Session struct {
		// DefaultFor lists the programs that start a detachable session when
		// launched from a terminal, unless --no-session.
		DefaultFor []string `json:"defaultFor"`
		Tmux       string   `json:"tmux"`
	} `json:"session"`
}

// ConfigMount binds Source at Target, by default Source itself. With
// ResolveTarget, it binds over the file that Target resolves to.
type ConfigMount struct {
	Source        string `json:"source"`
	Target        string `json:"target"`
	Mode          string `json:"mode"`
	ResolveTarget bool   `json:"resolveTarget"`
}

type Profile struct {
	Mounts []ConfigMount     `json:"mounts"`
	Env    map[string]string `json:"env"`
}

var (
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	mountModes     = map[string]mountKind{"ro": roBindMount, "rw": bindMount, "dev": devBindMount}

	defaultEnvAllow = []string{
		"PATH", "SHELL", "TERM", "COLORTERM", "TERMINFO", "TERMINFO_DIRS", "LANG", "LANGUAGE", "LC_*", "TZ",
		"USER", "LOGNAME", "EDITOR", "VISUAL", "PAGER", "NIX_PATH", "NIX_PROFILES",
		"NIX_SSL_CERT_FILE", "SSL_CERT_FILE", "LOCALE_ARCHIVE", "XDG_DATA_DIRS", "XDG_CONFIG_DIRS",
	}
)

func loadConfig() (*Config, error) {
	c := &Config{}
	if path := os.Getenv("BUBBLE_CONFIG"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("configuration: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(c)
		if _, trailing := decoder.Token(); err == nil && trailing != io.EOF {
			err = errors.New("unexpected data after the object")
		}
		if err != nil {
			return nil, fmt.Errorf("configuration %s: %w", path, err)
		}
		if err := c.validate(); err != nil {
			return nil, fmt.Errorf("configuration %s: %w", path, err)
		}
	}
	return c, c.setDefaults()
}

func (c *Config) setDefaults() error {
	if c.ID == "" {
		c.ID = "bubble"
	}
	if c.Home == "" {
		home := os.Getenv("HOME")
		if !filepath.IsAbs(home) {
			return errors.New("HOME must be an absolute path")
		}
		c.Home = filepath.Join(home, ".var", "app", "internal.bubble."+c.ID)
	}
	if c.Env.Allow == nil {
		c.Env.Allow = defaultEnvAllow
	}
	if c.Network.Mode == "" {
		c.Network.Mode = "internet"
	}
	return nil
}

func (c *Config) validate() error {
	if c.ID != "" && !idPattern.MatchString(c.ID) {
		return fmt.Errorf("id %q: expected [A-Za-z0-9][A-Za-z0-9._-]*", c.ID)
	}
	if c.Home != "" && !filepath.IsAbs(c.Home) {
		return fmt.Errorf("home %q must be absolute", c.Home)
	}
	for _, name := range c.Env.Allow {
		if !envNamePattern.MatchString(strings.TrimSuffix(name, "*")) {
			return fmt.Errorf("env.allow: invalid name %q", name)
		}
	}
	if err := validateEnv("env.set", c.Env.Set); err != nil {
		return err
	}
	if err := validateMounts("mounts", c.Mounts); err != nil {
		return err
	}
	for name, profile := range c.Profiles {
		if err := validateMounts("profiles."+name+".mounts", profile.Mounts); err != nil {
			return err
		}
		if err := validateEnv("profiles."+name+".env", profile.Env); err != nil {
			return err
		}
	}
	if _, ok := c.Profiles[c.DefaultProfile]; c.DefaultProfile != "" && !ok {
		return fmt.Errorf("defaultProfile %q is not in profiles", c.DefaultProfile)
	}
	if c.Network.Mode != "" && !slices.Contains(networkModes, c.Network.Mode) {
		return fmt.Errorf("network.mode %q: expected internet, host or none", c.Network.Mode)
	}
	if slices.ContainsFunc(c.Network.Allow, func(n ipv4Net) bool { return !n.IsValid() }) || slices.Contains(c.Network.HostPorts, portRange{}) {
		return errors.New("network.allow and network.hostPorts can't contain null")
	}
	if c.Session.Tmux != "" && !filepath.IsAbs(c.Session.Tmux) {
		return fmt.Errorf("session.tmux %q must be absolute", c.Session.Tmux)
	}
	return nil
}

// validateEnv checks variables to set. bwrap reads them from a file of
// NUL-separated arguments, so a NUL in a value would add arguments.
func validateEnv(field string, env map[string]string) error {
	for name, value := range env {
		if !envNamePattern.MatchString(name) {
			return fmt.Errorf("%s: invalid name %q", field, name)
		}
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("%s: %s contains a NUL character", field, name)
		}
	}
	return nil
}

func validateMounts(field string, mounts []ConfigMount) error {
	for _, m := range mounts {
		if !filepath.IsAbs(m.Source) || m.Target != "" && !filepath.IsAbs(m.Target) {
			return fmt.Errorf("%s: %q and %q must be absolute paths", field, m.Source, m.Target)
		}
		if _, ok := mountModes[m.Mode]; !ok {
			return fmt.Errorf("%s: %s has mode %q, expected ro, rw or dev", field, m.Source, m.Mode)
		}
	}
	return nil
}
