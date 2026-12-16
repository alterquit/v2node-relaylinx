package conf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	dir := t.TempDir()
	path := writeConfig(t, dir, `{"Nodes":[{"ApiHost":"https://Panel.Example.com/","NodeID":12,"ApiKey":"k"}]}`)
	c := New()
	if err := c.LoadFromPath(path); err != nil {
		t.Fatal(err)
	}
	n := c.NodeConfigs[0]
	if n.APIVersion != APIVersionAuto {
		t.Fatalf("ApiVersion default = %q, want auto", n.APIVersion)
	}
	want := filepath.Join(dir, "spool", "panel.example.com-12")
	if n.SpoolDir != want {
		t.Fatalf("SpoolDir = %q, want %q (next to the config file)", n.SpoolDir, want)
	}
	if n.SpoolMaxBytes != DefaultSpoolMaxMB<<20 {
		t.Fatalf("SpoolMaxBytes = %d", n.SpoolMaxBytes)
	}
	if *n.RetryCount != DefaultNodeRetryCount {
		t.Fatal("RetryCount default lost")
	}
}

func TestLoadAPIVersionAndSpool(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(t.TempDir(), "state")
	path := writeConfig(t, dir, `{"SpoolDir":"`+filepath.ToSlash(abs)+`","SpoolMaxMB":8,
	  "Nodes":[{"ApiHost":"https://a.example.com","NodeID":1,"ApiKey":"k","ApiVersion":" V3 "},
	           {"ApiHost":"http://127.0.0.1:8080","NodeID":2,"ApiKey":"k","ApiVersion":"v1"}]}`)
	c := New()
	if err := c.LoadFromPath(path); err != nil {
		t.Fatal(err)
	}
	if c.NodeConfigs[0].APIVersion != APIVersionV3 || c.NodeConfigs[1].APIVersion != APIVersionV1 {
		t.Fatalf("ApiVersion not normalised: %q %q", c.NodeConfigs[0].APIVersion, c.NodeConfigs[1].APIVersion)
	}
	if got := c.NodeConfigs[1].SpoolDir; got != filepath.Join(abs, "127.0.0.1_8080-2") {
		t.Fatalf("absolute SpoolDir: %q", got)
	}
	if c.NodeConfigs[0].SpoolMaxBytes != 8<<20 {
		t.Fatalf("SpoolMaxMB not applied: %d", c.NodeConfigs[0].SpoolMaxBytes)
	}

	path = writeConfig(t, dir, `{"SpoolDir":"data/spool","Nodes":[{"ApiHost":"https://a.example.com","NodeID":1,"ApiKey":"k"}]}`)
	c = New()
	if err := c.LoadFromPath(path); err != nil {
		t.Fatal(err)
	}
	if got := c.NodeConfigs[0].SpoolDir; got != filepath.Join(dir, "data", "spool", "a.example.com-1") {
		t.Fatalf("relative SpoolDir must be relative to the config file: %q", got)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"bad ApiVersion":      `{"Nodes":[{"ApiHost":"https://a.example.com","NodeID":1,"ApiKey":"k","ApiVersion":"v2.5"}]}`,
		"negative SpoolMaxMB": `{"SpoolMaxMB":-1,"Nodes":[{"ApiHost":"https://a.example.com","NodeID":1,"ApiKey":"k"}]}`,
	}
	for name, body := range cases {
		path := writeConfig(t, t.TempDir(), body)
		if err := New().LoadFromPath(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// SpoolDir is a top-level setting; a per-node "SpoolDir" in the file must not
// redirect one node's batches somewhere else.
func TestNodeSpoolDirNotReadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := writeConfig(t, dir, `{"Nodes":[{"ApiHost":"https://a.example.com","NodeID":1,"ApiKey":"k","SpoolDir":"/tmp/elsewhere"}]}`)
	c := New()
	if err := c.LoadFromPath(path); err != nil {
		t.Fatal(err)
	}
	if got := c.NodeConfigs[0].SpoolDir; !strings.HasPrefix(got, filepath.Join(dir, "spool")) {
		t.Fatalf("per-node SpoolDir was read from the file: %q", got)
	}
}

func TestSpoolName(t *testing.T) {
	cases := []struct {
		host string
		id   int
		want string
	}{
		{"https://panel.example.com", 12, "panel.example.com-12"},
		{"http://panel.example.com/", 12, "panel.example.com-12"},
		{"https://PANEL.example.com", 3, "panel.example.com-3"},
		{"http://127.0.0.1:18080", 1, "127.0.0.1_18080-1"},
		{"https://example.com/v2board", 5, "example.com_v2board-5"},
		{"https://[::1]:8443", 2, "1__8443-2"},
		{"", 4, "panel-4"},
	}
	for _, c := range cases {
		if got := SpoolName(c.host, c.id); got != c.want {
			t.Errorf("SpoolName(%q, %d) = %q, want %q", c.host, c.id, got, c.want)
		}
	}
}

func TestParseAPIVersion(t *testing.T) {
	for in, want := range map[string]string{"": "auto", "auto": "auto", "AUTO": "auto", "v1": "v1", " v3": "v3"} {
		if got, err := ParseAPIVersion(in); err != nil || got != want {
			t.Errorf("ParseAPIVersion(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"v2", "3", "latest"} {
		if _, err := ParseAPIVersion(in); err == nil {
			t.Errorf("ParseAPIVersion(%q) accepted", in)
		}
	}
}
