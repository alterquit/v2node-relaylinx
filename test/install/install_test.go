// Package install runs script/install.sh and script/v2node.sh in a sandbox:
// an update that goes wrong must leave the node running what it ran before.
package install

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const config = `{"Nodes":[{"ApiHost":"https://panel.example","NodeID":1,"ApiKey":"keep-me"}]}`

// binary is a stand-in for v2node that starts, or exits when it should serve.
func binary(version string, starts bool) string {
	code := 0
	if !starts {
		code = 1
	}
	return fmt.Sprintf("#!/bin/bash\n[[ $1 == version ]] && echo 'v2node %s' && exit 0\nexit %d\n", version, code)
}

// box is one sandbox run: files are what curl can fetch.
type box struct {
	t      *testing.T
	serve  string
	result string
}

func newBox(t *testing.T) *box {
	t.Helper()
	if exec.Command("unshare", "-m", "true").Run() != nil {
		t.Skip("needs root and unshare")
	}
	b := &box{t: t, serve: t.TempDir(), result: t.TempDir()}
	for _, name := range []string{"install.sh", "v2node.sh"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "script", name))
		if err != nil {
			t.Fatal(err)
		}
		b.file(name, data)
	}
	b.file("latest", []byte(`  "tag_name": "v9.0.0",`))
	return b
}

func (b *box) file(name string, data []byte) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.serve, name), data, 0o644); err != nil {
		b.t.Fatal(err)
	}
}

// release serves a zip as the release workflow makes it, with its checksums.
func (b *box) release(v2node string) {
	b.t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, data := range map[string]string{"v2node": v2node, "geoip.dat": "new geoip", "geosite.dat": "new geosite", "config.json": "{}"} {
		w, err := z.Create(name)
		if err != nil {
			b.t.Fatal(err)
		}
		w.Write([]byte(data))
	}
	z.Close()
	for _, arch := range []string{"64", "arm64-v8a"} {
		name := "v2node-linux-" + arch + ".zip"
		b.file(name, buf.Bytes())
		b.file(name+".dgst", []byte(fmt.Sprintf("SHA2-256= %x\n", sha256.Sum256(buf.Bytes()))))
	}
}

// run executes a script in the sandbox, on a machine where v2node 1.0.0 runs.
func (b *box) run(script string) (out string, ok bool) {
	b.t.Helper()
	setup := `
mkdir -p /usr/local/v2node /etc/v2node
cat > /usr/local/v2node/v2node <<'X'
` + binary("v1.0.0", true) + `X
chmod +x /usr/local/v2node/v2node
echo old geoip > /etc/v2node/geoip.dat
echo '` + config + `' > /etc/v2node/config.json; chmod 600 /etc/v2node/config.json
printf '# old unit\nExecStart=/usr/local/v2node/v2node server\n' > /etc/systemd/system/v2node.service
cp "$SCRIPTS/v2node.sh" /usr/bin/v2node; chmod +x /usr/bin/v2node
echo running > /etc/state
echo 'someone else' > /root/install.sh
( ` + script + ` )
echo $? > "$RESULT/code"
[[ -f /usr/local/v2node/v2node ]] && /usr/local/v2node/v2node version > "$RESULT/version"
cat /etc/state > "$RESULT/state"
stat -c %a /etc/v2node/config.json > "$RESULT/mode"
cp /etc/v2node/config.json /usr/bin/v2node /etc/v2node/geoip.dat /etc/systemd/system/v2node.service /root/install.sh "$RESULT/"
ls -d /usr/local/v2node* /etc/v2node/* > "$RESULT/files"
`
	cmd := exec.Command("unshare", "-m", "bash", "sandbox.sh", b.serve, b.result, "bash", "-c", setup)
	text, err := cmd.CombinedOutput()
	if err != nil {
		b.t.Skipf("the sandbox does not work here: %v\n%s", err, text)
	}
	return string(text), b.got("code") == "0"
}

func (b *box) got(name string) string {
	data, _ := os.ReadFile(filepath.Join(b.result, name))
	return strings.TrimSpace(string(data))
}

// want checks what every run must leave behind, and which version runs.
func (b *box) want(out, version string) {
	b.t.Helper()
	if v := b.got("version"); v != "v2node "+version {
		b.t.Errorf("installed: %q, want %s", v, version)
	}
	if s := b.got("state"); s != "running" {
		b.t.Errorf("the service is %q", s)
	}
	if b.got("config.json") != config || b.got("mode") != "600" {
		b.t.Errorf("config.json changed: %s (mode %s)", b.got("config.json"), b.got("mode"))
	}
	if strings.Contains(b.got("files"), "v2node.new") || strings.Contains(b.got("files"), "v2node.old") || strings.Contains(b.got("files"), ".dat.new") {
		b.t.Errorf("left behind:\n%s", b.got("files"))
	}
	if b.t.Failed() {
		b.t.Log(out)
	}
}

const update = `/usr/bin/v2node update`

func TestUpdate(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", true))
	out, ok := b.run(update)
	b.want(out, "v9.0.0")
	if !ok || !strings.Contains(out, "更新完成") {
		t.Errorf("not reported as done:\n%s", out)
	}
	if b.got("geoip.dat") != "new geoip" || !strings.Contains(b.got("v2node.service"), "Restart=always") {
		t.Error("geo data or service file not updated")
	}
	if b.got("install.sh") != "someone else" {
		t.Error("an install.sh of other software in the current folder was removed")
	}
}

// Whatever goes wrong before the new version is known to run must not touch
// the running one.
func TestFailedUpdateChangesNothing(t *testing.T) {
	cases := map[string]func(b *box){
		"no such release": func(b *box) {},
		"version lookup fails": func(b *box) {
			b.release(binary("v9.0.0", true))
			os.Remove(filepath.Join(b.serve, "latest"))
		},
		"broken download": func(b *box) {
			b.release(binary("v9.0.0", true))
			for _, a := range []string{"64", "arm64-v8a"} {
				b.file("v2node-linux-"+a+".zip", []byte("half a file"))
			}
		},
		"no checksum": func(b *box) {
			b.release(binary("v9.0.0", true))
			for _, a := range []string{"64", "arm64-v8a"} {
				os.Remove(filepath.Join(b.serve, "v2node-linux-"+a+".zip.dgst"))
			}
		},
		"another architecture": func(b *box) { b.release("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xf3\x00") },
		"no installer":         func(b *box) { os.Remove(filepath.Join(b.serve, "install.sh")) },
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			prepare(b)
			out, ok := b.run(update)
			b.want(out, "v1.0.0")
			if ok || strings.Contains(out, "更新完成") {
				t.Errorf("a failed update was reported as done:\n%s", out)
			}
			if strings.Contains(b.got("systemctl"), "restart") || strings.Contains(b.got("systemctl"), "stop") {
				t.Errorf("the service was touched:\n%s", b.got("systemctl"))
			}
		})
	}
}

func TestVersionThatDoesNotStartIsRolledBack(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", false))
	out, ok := b.run(update)
	b.want(out, "v1.0.0")
	if ok || strings.Contains(out, "更新完成") || strings.Contains(out, "重启成功") {
		t.Errorf("reported as done:\n%s", out)
	}
	if !strings.Contains(b.got("v2node.service"), "# old unit") {
		t.Error("the service file is not the old one")
	}
}

func TestFailedScriptUpdateKeepsTheScript(t *testing.T) {
	b := newBox(t)
	os.Remove(filepath.Join(b.serve, "v2node.sh"))
	out, _ := b.run(`/usr/bin/v2node update_shell </dev/null`)
	if !strings.Contains(b.got("v2node"), "show_menu") {
		t.Errorf("/usr/bin/v2node is gone or empty:\n%s", out)
	}
}

func TestFirstInstallWithArguments(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", true))
	out, ok := b.run(`rm -rf /usr/local/v2node /etc/v2node /etc/systemd/system/v2node.service /etc/state
cp "$SCRIPTS/install.sh" /root/install.sh
bash install.sh --api-host https://panel.example --node-id 3 --api-key k`)
	if !ok || b.got("version") != "v2node v9.0.0" || b.got("state") != "running" || b.got("mode") != "600" ||
		!strings.Contains(b.got("config.json"), `"NodeID": 3`) {
		t.Errorf("not installed: %q %q\n%s", b.got("version"), b.got("state"), out)
	}
}
