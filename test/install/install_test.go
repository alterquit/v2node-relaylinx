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
	for _, name := range []string{"install.sh", "v2node.sh", "updater.sh"} {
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

// One command on a new server: v2node and, when the panel can use it, the updater. It never keeps v2node from running.
func TestFirstInstallBringsTheUpdater(t *testing.T) {
	arguments := `bash install.sh --api-host https://panel.example/ --node-id 3 --api-key k`
	for name, c := range map[string]struct {
		probe, install, status string
		want                   bool
	}{
		"panel with updates":          {"401", arguments, "200", true},
		"asked for the config":        {"401", `printf 'y\nhttps://panel.example/\n3\nk\n' | bash install.sh`, "200", true},
		"plain panel":                 {"404", arguments, "200", false},
		"panel does not answer":       {"000", arguments, "200", false},
		"not over plain http":         {"401", strings.Replace(arguments, "https:", "http:", 1), "200", false},
		"panel refuses it then":       {"401", arguments, "401", false},
		"without systemd":             {"401", `rmdir /run/systemd/system; ` + arguments, "200", false},
		"no config, so nobody to ask": {"401", `echo n | bash install.sh`, "200", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			b.release(binary("v9.0.0", true))
			b.file("probe", []byte(c.probe))
			b.panel(1, c.status, `{"data":{}}`)
			out, ok := b.run(`rm -rf /usr/local/v2node /etc/v2node /etc/systemd/system/v2node.service /etc/state
cp "$SCRIPTS/install.sh" /root/install.sh
` + c.install + `; code=$?
ls /usr/local/bin/v2node-updater /etc/systemd/system/v2node-updater.timer > "$RESULT/set-up" 2>/dev/null
exit $code`)
			configured := !strings.HasPrefix(c.install, "echo n") // without a config it is installed and not started
			if !ok || b.got("version") != "v2node v9.0.0" || (b.got("state") == "running") != configured {
				t.Errorf("v2node: ok=%v %q %q\n%s", ok, b.got("version"), b.got("state"), out)
			}
			if (b.got("set-up") != "") != c.want || strings.Contains(out, "没有装好") != (c.status == "401") {
				t.Errorf("updater: %q\n%s", b.got("set-up"), out)
			}
		})
	}
}

// updater sets the updater up on the machine of run and lets it ask n times.
func updater(n int) string {
	return `bash "$SCRIPTS/updater.sh" install || exit 9
cat /etc/systemd/system/v2node-updater.* > "$RESULT/units"
stat -c %a /usr/local/bin/v2node-updater > "$RESULT/updater-mode"
code=0
for i in $(seq ` + fmt.Sprint(n) + `); do
	/usr/local/bin/v2node-updater run || code=$?
done
cp /var/lib/v2node-updater/job "$RESULT/job" 2>/dev/null
stat -c %a /var/lib/v2node-updater/id /usr/local/v2node > "$RESULT/modes"
exit $code`
}

func (b *box) panel(n int, status, answer string) {
	b.file(fmt.Sprintf("panel.%d", n), []byte(status+"\n"+answer))
}

func TestUpdaterInstallsWhatThePanelSays(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", true))
	b.panel(2, "200", `{"data":{"version":"v9.0.0","job":"12-1"}}`) // 1 is the question of "install"
	out, ok := b.run(updater(2))
	b.want(out, "v9.0.0")
	said := strings.Split(b.got("panel"), "\n")
	if !ok || len(said) != 5 {
		t.Fatalf("asked %d times:\n%s\n%s", len(said), b.got("panel"), out)
	}
	for i, want := range []string{
		`"nodes":[1],"version":"v1.0.0","running":true,"restarts":2}`,
		`"version":"v1.0.0"`,
		`"version":"v1.0.0","running":true,"restarts":2,"job":{"id":"12-1","state":"installing"}}`,
		`"version":"v9.0.0","running":true,"restarts":2,"job":{"id":"12-1","state":"installed"}}`,
		`"version":"v9.0.0","running":true,"restarts":2,"job":{"id":"12-1","state":"installed"}}`,
	} {
		if !strings.Contains(said[i], want) || said[i][:48] != said[0][:48] {
			t.Errorf("question %d: %s\nwant %s", i, said[i], want)
		}
	}
	if !strings.Contains(b.got("curl"), "/v9.0.0/script/install.sh") {
		t.Errorf("not the script of that version:\n%s", b.got("curl"))
	}
	if strings.Contains(b.got("curl-args"), "keep-me") || strings.Contains(b.got("panel"), "keep-me") || !strings.Contains(b.got("curl-config"), `header = "Authorization: Bearer keep-me"`) {
		t.Errorf("the key belongs in curl's config only:\n%s", b.got("curl-args"))
	}
	if b.got("modes") != "600\n755" || b.got("updater-mode") != "755" {
		t.Errorf("modes: %q %q", b.got("modes"), b.got("updater-mode"))
	}
	if u := b.got("units"); !strings.Contains(u, "ExecStart=/usr/local/bin/v2node-updater run") || !strings.Contains(u, "OnUnitInactiveSec=60") || !strings.Contains(b.got("systemctl"), "enable v2node-updater.timer") {
		t.Errorf("units:\n%s", u)
	}
}

func TestUpdaterThatFailsSaysSoAndTriesOnce(t *testing.T) {
	cases := map[string]struct {
		prepare func(b *box)
		want    string
	}{
		"does not start":                 {func(b *box) { b.release(binary("v9.0.0", false)) }, `"reason":"install","detail":"已恢复原来的版本并正在运行：v2node v1.0.0"`},
		"no such release":                {func(b *box) {}, `"reason":"install","detail":"原有的 v2node 没有改动"`},
		"another version in the package": {func(b *box) { b.release(binary("v1.0.0", true)) }, `"reason":"install"`},
		"no script":                      {func(b *box) { os.Remove(filepath.Join(b.serve, "install.sh")) }, `"reason":"download"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			c.prepare(b)
			b.panel(2, "200", `{"data":{"version":"v9.0.0","job":"12-1"}}`)
			b.panel(5, "200", `{"data":{"version":"v9.0.0","job":"12-1"}}`) // a panel that lost the report
			out, ok := b.run(updater(2))
			b.want(out, "v1.0.0")
			if ok || !strings.Contains(b.got("job"), `"id":"12-1","state":"failed",`+c.want) {
				t.Errorf("job: %s\n%s", b.got("job"), out)
			}
			if n := strings.Count(b.got("curl"), "/v9.0.0/script/install.sh"); n != 1 {
				t.Errorf("tried %d times", n)
			}
		})
	}
}

// The reason that goes to the panel is cut between characters, whatever the locale.
func TestUpdaterCutsALongReason(t *testing.T) {
	b := newBox(t)
	b.file("install.sh", []byte("echo '"+strings.Repeat("磁盘空间不足", 50)+"'; exit 1\n"))
	b.panel(2, "200", `{"data":{"version":"v9.0.0","job":"12-1"}}`)
	out, _ := b.run("export LC_ALL=C\n" + updater(1))
	b.want(out, "v1.0.0")
	if want := `"detail":"` + strings.Repeat("磁盘空间不足", 33) + `磁盘"}`; !strings.HasSuffix(b.got("job"), want) {
		t.Errorf("job: %s", b.got("job"))
	}
}

// RHEL 9 and its relatives: curl can come from curl-minimal, and dnf and yum
// install nothing at all when curl is among what they are asked for.
const curlMinimal = `
for p in dnf yum; do cat > "${SCRIPTS%/*}/bin/$p" <<'X'
#!/bin/bash
echo "$*" >> "$RESULT/dnf"
[[ " $* " != *" curl "* ]] || { echo "curl-minimal conflicts with curl"; exit 1; }
[[ " $* " != *" jq "* ]] || cp /usr/bin/jq.away /usr/bin/jq
X
chmod +x "${SCRIPTS%/*}/bin/$p"; done
printf '#!/bin/bash\nprintf "%%s\\n" epel-release curl-minimal\n' > "${SCRIPTS%/*}/bin/rpm"; chmod +x "${SCRIPTS%/*}/bin/rpm"
`

func TestUpdaterInstallsOnlyWhatIsMissing(t *testing.T) {
	b := newBox(t)
	out, ok := b.run(curlMinimal + `[[ -x /usr/bin/jq ]] || { echo "no jq in /usr/bin here"; exit 7; }
mv /usr/bin/jq /usr/bin/jq.away; for p in $(type -ap apt-get); do rm -f "$p"; done; hash -r
` + updater(1))
	if b.got("code") == "7" {
		t.Skip(out)
	}
	b.want(out, "v1.0.0")
	if !ok || b.got("dnf") != "install -y jq" || b.got("units") == "" {
		t.Errorf("dnf was asked for %q\n%s", b.got("dnf"), out)
	}
}

func TestInstallBesideCurlMinimal(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", true))
	out, _ := b.run(curlMinimal + "echo 'Rocky Linux release 9.5' > /etc/redhat-release; echo 'VERSION_ID=\"9.5\"' > /etc/os-release\n" + update)
	b.want(out, "v9.0.0")
	if b.got("dnf") != "install -y wget unzip tar cronie socat ca-certificates pv" {
		t.Errorf("yum was asked for %q\n%s", b.got("dnf"), out)
	}
}

// The panel can't make a server run anything but a newer published version.
func TestUpdaterRefuses(t *testing.T) {
	for name, answer := range map[string]string{
		"an older version":  `{"data":{"version":"v0.9.0","job":"1-1"}}`,
		"the same version":  `{"data":{"version":"v1.0.0","job":"1-1"}}`,
		"a branch":          `{"data":{"version":"main","job":"1-1"}}`,
		"a path":            `{"data":{"version":"v9.0.0/../../x","job":"1-1"}}`,
		"a command":         `{"data":{"version":"v9.0.0;id","job":"1-1"}}`,
		"two lines":         `{"data":{"version":"v9.0.0\nid","job":"1-1"}}`,
		"an odd job":        `{"data":{"version":"v9.0.0","job":"$(id)"}}`,
		"a web page":        `<html></html>`,
		"an endless answer": `{"data":{"version":"v9.0.0","job":"1-1","x":"` + strings.Repeat("x", 1<<20) + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			b.release(binary("v9.0.0", true))
			b.panel(2, "200", answer)
			out, _ := b.run(updater(1))
			b.want(out, "v1.0.0")
			if strings.Contains(b.got("curl"), "script/install.sh") {
				t.Errorf("fetched an installer:\n%s", b.got("curl"))
			}
		})
	}
}

func TestUpdaterAfterAnInterruption(t *testing.T) {
	b := newBox(t)
	out, _ := b.run(`mkdir -p /var/lib/v2node-updater; echo '{"id":"5-1","state":"installing"}' > /var/lib/v2node-updater/job
` + updater(1))
	b.want(out, "v1.0.0")
	if !strings.Contains(b.got("job"), `"id":"5-1","state":"failed","reason":"interrupted"`) || !strings.Contains(b.got("panel"), "interrupted") {
		t.Errorf("job: %s\n%s", b.got("job"), out)
	}
}

// The old version is moved away, the new one is not there yet, and the power goes.
func TestUpdaterPutsTheOldVersionBack(t *testing.T) {
	b := newBox(t)
	out, _ := b.run(`mkdir -p /var/lib/v2node-updater; echo '{"id":"5-1","state":"installing"}' > /var/lib/v2node-updater/job
cp "$SCRIPTS/updater.sh" /root/u; mv /usr/local/v2node /usr/local/v2node.old; echo auto-restart > /etc/state; bash /root/u run`)
	b.want(out, "v1.0.0")
	if !strings.Contains(b.got("panel"), `"version":"v1.0.0","running":true,"restarts":2,"job":{"id":"5-1","state":"failed","reason":"interrupted"`) {
		t.Errorf("%s\n%s", b.got("panel"), out)
	}
}

// The power goes seconds after the swap: the new program and its unit are there, but empty.
func TestUpdaterPutsTheOldVersionBackForAnEmptyOne(t *testing.T) {
	b := newBox(t)
	out, _ := b.run(`mkdir -p /var/lib/v2node-updater; echo '{"id":"5-1","state":"installing"}' > /var/lib/v2node-updater/job
cp "$SCRIPTS/updater.sh" /root/u; unit=/etc/systemd/system/v2node.service
mv /usr/local/v2node /usr/local/v2node.old; cp $unit /usr/local/v2node.old/service.bak
mkdir /usr/local/v2node; : > /usr/local/v2node/v2node; : > $unit; echo auto-restart > /etc/state; bash /root/u run`)
	b.want(out, "v1.0.0")
	if !strings.Contains(b.got("panel"), `"version":"v1.0.0","running":true,"restarts":2,"job":{"id":"5-1","state":"failed","reason":"interrupted"`) {
		t.Errorf("%s\n%s", b.got("panel"), out)
	}
}

// An installation that is still going on would put v2node back after it was removed.
func TestUninstallWaitsForAnUpdate(t *testing.T) {
	b := newBox(t)
	out, _ := b.run(`mkdir -p /var/lib/v2node-updater; cp "$SCRIPTS/updater.sh" /usr/local/bin/v2node-updater; chmod +x /usr/local/bin/v2node-updater
(flock 9; read -rt 2 < <(tail -f /dev/null); echo done > "$RESULT/update") 9> /var/lib/v2node-updater/lock &
until ! flock -n /var/lib/v2node-updater/lock true; do :; done
/usr/local/bin/v2node-updater uninstall; cat "$RESULT/update" > "$RESULT/then"; ls -d /var/lib/v2node-updater > "$RESULT/after" 2>/dev/null`)
	if strings.TrimSpace(b.got("then")) != "done" || b.got("after") != "" || !strings.Contains(out, "正在更新") {
		t.Errorf("then %q, after %q\n%s", b.got("then"), b.got("after"), out)
	}
}

// A power cut can leave the job file empty, cut off or full of zeros. The
// server has to go on asking, and to take the next update.
func TestUpdaterWithABrokenJobFile(t *testing.T) {
	for _, file := range []string{``, `{"id":"5-1","sta`, `\0\0\0\0`, `[1]`} {
		t.Run(file, func(t *testing.T) {
			b := newBox(t)
			b.release(binary("v9.0.0", true))
			b.panel(3, "200", `{"data":{"version":"v9.0.0","job":"12-1"}}`)
			out, ok := b.run(`mkdir -p /var/lib/v2node-updater; printf '` + file + `' > /var/lib/v2node-updater/job
` + updater(2))
			b.want(out, "v9.0.0")
			if said := strings.Split(b.got("panel"), "\n"); !ok || strings.Contains(said[0], `"job"`) || !strings.Contains(b.got("job"), `"id":"12-1","state":"installed"`) {
				t.Errorf("job: %s\n%s\n%s", b.got("job"), b.got("panel"), out)
			}
		})
	}
}

func TestUpdaterIsNotSetUpWhenItCouldNotWork(t *testing.T) {
	many := `{"log":{},"nodes":[{"apihost":"https://panel.example/","nodeid":"7","apikey":"a\"b"},{"ApiHost":"https://panel.example/","NodeID":3,"ApiKey":"a\"b"},{"ApiHost":"https://other.example","NodeID":9,"ApiKey":"k"}]}`
	for name, c := range map[string]struct{ config, status, answer, want string }{
		"wrong key":        {config, "401", `{"error":{"code":"unauthorized"}}`, "不接受"},
		"not switched on":  {config, "404", `{"message":""}`, "没有开启"},
		"node not found":   {config, "404", `{"error":{"code":"node_not_found"}}`, "没有节点 1"},
		"panel broken":     {config, "502", `<html>`, "HTTP 502"},
		"plain http":       {strings.Replace(config, "https", "http", 1), "200", `{"data":{}}`, "不是 https"},
		"no nodes":         {`{"Nodes":[]}`, "200", `{"data":{}}`, "没有节点"},
		"not JSON":         {`{"Nodes":`, "200", `{"data":{}}`, "读不懂"},
		"first is deleted": {many, "404", `{"error":{"code":"node_not_found"}}`, "节点 3 7"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			b.panel(1, c.status, c.answer)
			b.file("config", []byte(c.config))
			out, ok := b.run(`cp "$SERVE/config" /etc/v2node/config.json
bash "$SCRIPTS/updater.sh" install; code=$?
ls /usr/local/bin/v2node-updater /etc/systemd/system/v2node-updater.timer > "$RESULT/set-up" 2>/dev/null
echo '` + config + `' > /etc/v2node/config.json
exit $code`)
			good := name == "first is deleted" // node 3 is not there, 7 answers
			if ok != good || !strings.Contains(out, c.want) || (b.got("set-up") != "") != good {
				t.Errorf("code ok=%v, set up: %q\n%s", ok, b.got("set-up"), out)
			}
			if good && (!strings.Contains(b.got("curl-args"), "X-Node-Id: 7") || !strings.Contains(b.got("curl-config"), `Bearer a\"b"`) || !strings.Contains(b.got("panel"), `"nodes":[3,7]`)) {
				t.Errorf("%s\n%s\n%s", b.got("curl-args"), b.got("curl-config"), b.got("panel"))
			}
		})
	}
}

func TestUpdaterGoesWithV2node(t *testing.T) {
	b := newBox(t)
	b.release(binary("v9.0.0", true))
	// An update by hand brings the updater of main, and only where there is one.
	out, _ := b.run(`/usr/bin/v2node update; ls /usr/local/bin/v2node-updater 2>/dev/null > "$RESULT/before"
bash "$SCRIPTS/updater.sh" install; echo '# old' > /usr/local/bin/v2node-updater; /usr/bin/v2node update v9.0.0
cp /usr/local/bin/v2node-updater "$RESULT/updater"
/usr/local/bin/v2node-updater uninstall; ls -d /usr/local/bin/v2node-updater* /var/lib/v2node-updater /etc/systemd/system/v2node-updater* > "$RESULT/after" 2>/dev/null`)
	b.want(out, "v9.0.0")
	if b.got("before") != "" || !strings.Contains(b.got("updater"), "ask_panel") || b.got("after") != "" {
		t.Errorf("before %q, after %q\n%s", b.got("before"), b.got("after"), out)
	}
}
