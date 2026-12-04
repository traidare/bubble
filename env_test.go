package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// direnvDiff encodes a DIRENV_DIFF in which direnv set next.
func direnvDiff(t *testing.T, next map[string]string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"p": map[string]string{"OLD": "x"}, "n": next})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.URLEncoding.EncodeToString(b.Bytes())
}

func TestEnvironment(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	cfg := &Config{ID: "llms"}
	cfg.Env.Allow = []string{"PATH", "LC_*", "MISSING"}
	cfg.Env.Set = map[string]string{"BYPASS_NETNS": "1", "PATH": "/set/bin"}
	p := &plan{cfg: cfg, opts: &options{env: []string{"EXTRA", "ABSENT"}}, sid: "0123456789ab", profile: "1"}
	environ := []string{
		"PATH=/bin", "LC_ALL=C", "LC_TIME=x", "LCX=no", "SECRET=s", "EXTRA=e", "DEVSHELL=d=with=equals",
		"DIRENV_DIFF=" + direnvDiff(t, map[string]string{"DEVSHELL": "old-value", "GONE": "g"}) + "\n",
		"HOME=/host", "BUBBLE_ID=fake", "BUBBLE_SESSION=fake", "XDG_RUNTIME_DIR=/host/run", "NOEQUALS",
	}
	got, err := p.environment(Profile{Env: map[string]string{"CLAUDE_CONFIG_DIR": "/c", "BYPASS_NETNS": "2"}}, environ)
	want := map[string]string{
		"BUBBLE_ID": "llms", "BUBBLE_PROFILE": "1", "BUBBLE_SESSION": "0123456789ab", "BYPASS_NETNS": "2", "CLAUDE_CONFIG_DIR": "/c",
		"DEVSHELL": "d=with=equals", "EXTRA": "e", "HOME": "/home/u", "LC_ALL": "C", "LC_TIME": "x", "PATH": "/set/bin",
		"XDG_RUNTIME_DIR": fmt.Sprintf("/run/user/%d", os.Getuid()),
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("environment = %q, %v;\nwant %q", got, err, want)
	}
	p.profile = ""
	if got, err := p.environment(Profile{}, nil); err != nil || got["BUBBLE_PROFILE"] != "" {
		t.Errorf("without a profile: %q, %v", got, err)
	}
	for _, diff := range []string{"!!", base64.URLEncoding.EncodeToString([]byte("not zlib"))} {
		if _, err := p.environment(Profile{}, []string{"DIRENV_DIFF=" + diff}); err == nil || !strings.HasPrefix(err.Error(), "DIRENV_DIFF: ") {
			t.Errorf("DIRENV_DIFF %s: %v", diff, err)
		}
	}
}
