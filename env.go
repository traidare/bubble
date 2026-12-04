package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
)

func (p *plan) environment(profile Profile, environ []string) (map[string]string, error) {
	var direnv map[string]string
	for _, entry := range environ {
		if diff, ok := strings.CutPrefix(entry, "DIRENV_DIFF="); ok && diff != "" {
			var err error
			if direnv, err = direnvVariables(diff); err != nil {
				return nil, fmt.Errorf("DIRENV_DIFF: %w", err)
			}
		}
	}
	env := map[string]string{}
	for _, entry := range environ {
		name, value, ok := strings.Cut(entry, "=")
		_, fromDirenv := direnv[name]
		if ok && (fromDirenv || slices.Contains(p.opts.env, name) || slices.ContainsFunc(p.cfg.Env.Allow, func(pattern string) bool {
			prefix, isPrefix := strings.CutSuffix(pattern, "*")
			return name == pattern || isPrefix && strings.HasPrefix(name, prefix)
		})) {
			env[name] = value
		}
	}
	maps.Copy(env, p.cfg.Env.Set)
	maps.Copy(env, profile.Env)
	env["HOME"] = os.Getenv("HOME")
	env["XDG_RUNTIME_DIR"] = sandboxRuntimeDir()
	env["BUBBLE_ID"] = p.cfg.ID
	env["BUBBLE_SESSION"] = p.sid
	if p.profile != "" {
		env["BUBBLE_PROFILE"] = p.profile
	}
	return env, nil
}

// direnvVariables returns the variables that direnv set, which DIRENV_DIFF
// stores under "n". The sandbox gets their names only, with the host's current
// values.
func direnvVariables(diff string) (map[string]string, error) {
	compressed, err := base64.URLEncoding.DecodeString(strings.TrimSpace(diff))
	if err != nil {
		return nil, err
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Next map[string]string `json:"n"`
	}
	err = json.Unmarshal(data, &parsed)
	return parsed.Next, err
}
