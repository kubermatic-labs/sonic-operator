// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
)

const testJoinToken = "join-token-that-must-not-show"

type fixedIssuer struct{}

func (fixedIssuer) IssueToken(context.Context, *networkingv1alpha1.Switch) (string, error) {
	return testJoinToken, nil
}

func digestOf(data string) string {
	sum := sha256.Sum256([]byte(data))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ztpHost is a switch for the generated script: its absolute paths live
// under root, and the SONiC and systemd programs are stubs in root/bin.
type ztpHost struct {
	t                   *testing.T
	root                string
	server              *httptest.Server
	served              map[string]string
	switchlet, watchdog string
	install             SwitchletInstall
	serverURL           string
	serverCA            []byte
	sw                  *networkingv1alpha1.Switch
	// edit changes the script before it runs, if set.
	edit   func(string) string
	issuer TokenIssuer
}

// artifact is a program that notes every run and prints its version.
func (h *ztpHost) artifact(program, version string) string {
	return "#!/bin/sh\necho " + program + version + " >>" + h.path("ran") + "\necho " + program + " " + version + "\n"
}

func (h *ztpHost) path(p string) string { return filepath.Join(h.root, p) }

func (h *ztpHost) write(p, content string, mode os.FileMode) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(p), []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Chmod(h.path(p), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ztpHost) read(p string) string {
	h.t.Helper()
	data, err := os.ReadFile(h.path(p))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *ztpHost) missing(p string) bool {
	_, err := os.Lstat(h.path(p))
	return os.IsNotExist(err)
}

func (h *ztpHost) setArtifacts(version string) {
	h.switchlet, h.watchdog = h.artifact("sonic-operator-switchlet", version), h.artifact("sonic-operator-host-recovery", version)
	h.served = map[string]string{"/switchlet": h.switchlet, "/watchdog": h.watchdog}
	h.install.Switchlet = enrollment.SwitchletArtifact{URL: h.server.URL + "/switchlet?sig=url-secret", Digest: digestOf(h.switchlet)}
	h.install.Watchdog = enrollment.SwitchletArtifact{URL: h.server.URL + "/watchdog?sig=url-secret", Digest: digestOf(h.watchdog)}
}

func newZTPHost(t *testing.T) *ztpHost {
	t.Helper()
	for _, program := range []string{"python3", "curl", "flock", "bash"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Skipf("%s not available", program)
		}
	}
	h := &ztpHost{t: t, root: t.TempDir(), issuer: fixedIssuer{}}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := h.served[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(h.server.Close)
	h.setArtifacts("v1")
	h.install.WriteCeiling = DefaultSwitchletWriteCeiling
	h.sw = &networkingv1alpha1.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-1"},
		Spec: networkingv1alpha1.SwitchSpec{
			ZTP: &networkingv1alpha1.ZTP{SourceAddress: "192.0.2.10"}, ProvisioningGeneration: 1,
			MacAddress: "aa:bb:cc:00:00:01", SerialNumber: "SN-1",
		},
	}
	for _, dir := range []string{"host", "usr/local/sbin", "etc/systemd/system"} {
		if err := os.MkdirAll(h.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.write("etc/sonic/sonic_version.yml", "build_version: test\n", 0o644)
	h.write("etc/sonic/config_db.json", `{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}},"PORT":{"Ethernet0":{"lanes":"1"}}}`, 0o644)
	h.write("live.json", `{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}},"PORT":{"Ethernet0":{"lanes":"1"}}}`, 0o644)
	h.write("serial", "SN-1\n", 0o644)
	calls := h.path("calls")
	stub := func(name, body string) {
		h.write("bin/"+name, "#!/bin/bash\n"+body+"\n", 0o755)
	}
	note := func(name string) string { return "echo \"" + name + " $*\" >>" + calls }
	stub("config", note("config"))
	stub("sleep", "")
	stub("sync", "")
	stub("chown", "")
	stub("decode-syseeprom", "cat "+h.path("serial"))
	// install as another user than root: without the owner.
	stub("install", `args=()
while [ $# -gt 0 ]; do
  case "$1" in -o | -g) shift 2 ;; *) args+=("$1"); shift ;; esac
done
exec `+mustLookPath(t, "install")+` "${args[@]}"`)
	stub("systemctl", note("systemctl")+`
if [ "$*" = "start sonic-operator-host-recovery.service" ]; then
  [ ! -e `+h.path("watchdog-fails")+` ] || exit 1
  echo '{}' >`+h.path("host/sonic-operator-transaction-journal/watchdog.json")+`
fi
if [ "$*" = "enable sonic-operator-switchlet.service" ] && [ -e `+h.path("enable-fails")+` ]; then
  exit 1
fi
if [ "$1" = is-active ] && [ -e `+h.path("start-fails")+` ]; then
  exit 3
fi`)
	// -d reads the running configuration, -H -k SKU the hardware description.
	stub("sonic-cfggen", `if [ "$1" = -d ]; then cat `+h.path("live.json")+`; else cat `+h.path("hardware.json")+`; fi`)
	stub("sonic-db-cli", note("sonic-db-cli")+`
if [ "$2" = HGET ]; then
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["DEVICE_METADATA"]["localhost"].get(sys.argv[2], ""))' `+h.path("live.json")+` "$4"
else
  python3 -c '
import json, sys
db = json.load(open(sys.argv[1]))
table, key = sys.argv[2].split("|", 1)
db.setdefault(table, {}).setdefault(key, {}).update(zip(sys.argv[3::2], sys.argv[4::2]))
json.dump(db, open(sys.argv[1], "w"))' `+h.path("live.json")+` "${@:3}"
fi`)
	stub("docker", note("docker")+"\necho 'frrcfgd RUNNING pid 1'")
	return h
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not available", name)
	}
	return p
}

// script fetches the generated script like a switch and moves its paths
// under the test's root.
func (h *ztpHost) script() (int, string) {
	h.t.Helper()
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		h.t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterGenerated(mux, fake.NewClientBuilder().WithScheme(scheme).WithObjects(h.sw.DeepCopy()).Build(), GeneratedOptions{
		Enrollment: &EnrollmentOptions{Issuer: h.issuer, APIServer: "https://api.example:6443", Install: &h.install, ServerURL: h.serverURL, ServerCABundle: h.serverCA}})
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, dir := range []string{"/host/", "/etc/", "/var/lib/", "/usr/local/sbin/"} {
		for _, before := range []string{"'", "\"", " ", "="} {
			body = strings.ReplaceAll(body, before+dir, before+h.root+dir)
		}
	}
	return rec.Code, body
}

func (h *ztpHost) run(bashArgs ...string) (string, error) {
	h.t.Helper()
	code, script := h.script()
	if code != http.StatusOK {
		h.t.Fatalf("GET /ztp: %d: %s", code, script)
	}
	if h.edit != nil {
		script = h.edit(script)
	}
	h.write("ztp.sh", script, 0o600)
	cmd := exec.Command("bash", append(bashArgs, h.path("ztp.sh"))...)
	cmd.Env = append(os.Environ(), "PATH="+h.path("bin")+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	encoded := base64.StdEncoding.EncodeToString([]byte(testJoinToken))
	if strings.Contains(string(out), testJoinToken) || strings.Contains(string(out), encoded[:20]) {
		h.t.Errorf("the script printed the join token:\n%s", out)
	}
	if len(bashArgs) == 0 && strings.Contains(string(out), "url-secret") {
		h.t.Errorf("the script printed the query of the artifact URL:\n%s", out)
	}
	return string(out), err
}

func (h *ztpHost) calls() string {
	data, _ := os.ReadFile(h.path("calls"))
	return string(data)
}

const (
	testSwitchletPath = "usr/local/sbin/sonic-operator-switchlet"
	testWatchdogPath  = "usr/local/sbin/sonic-operator-host-recovery"
	testBootstrap     = "etc/sonic-operator/enrollment/bootstrap.json"
	testUnitPath      = "etc/systemd/system/sonic-operator-switchlet.service"
	testTxnDir        = "host/sonic-operator-transaction-journal"
)

// A fresh switch gets the watchdog, then the bootstrap, then the switchlet;
// a second run changes and restarts nothing.
func TestGeneratedScriptInstallsSwitchletAndWatchdog(t *testing.T) {
	h := newZTPHost(t)
	out, err := h.run()
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	if h.read(testSwitchletPath) != h.switchlet || h.read(testWatchdogPath) != h.watchdog {
		t.Error("the binaries are not the artifacts")
	}
	want, _ := host.EncodeFleetRecoveryConfig(host.FleetLayoutV2)
	if got := h.read("etc/sonic/sonic-operator-host-recovery.json"); got != string(want) {
		t.Errorf("recovery configuration %s, want %s", got, want)
	}
	if h.read("etc/systemd/system/sonic-operator-host-recovery.timer") != string(host.RecoveryTimerUnit()) ||
		h.read("etc/systemd/system/sonic-operator-host-recovery.service") != string(host.RecoveryServiceUnit()) {
		t.Error("the watchdog's units differ from the ones the switchlet expects")
	}
	for p, mode := range map[string]os.FileMode{testSwitchletPath: 0o755, testWatchdogPath: 0o755, testUnitPath: 0o644,
		"etc/sonic/sonic-operator-host-recovery.json": 0o600, testTxnDir: 0o700, "var/lib/sonic-operator/switchlet": 0o700, "host/sonic-operator-network-journal": 0o700} {
		if info, err := os.Stat(h.path(p)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want mode %o", p, info, err, mode)
		}
	}
	if !strings.Contains(h.read(testBootstrap), testJoinToken) {
		t.Error("no bootstrap with the join token")
	}
	if !strings.Contains(out, "there is no host profile for this SONiC image") {
		t.Errorf("the missing host profile is not reported: %s", out)
	}
	calls := h.calls()
	order := []string{"systemctl daemon-reload", "systemctl start sonic-operator-host-recovery.service",
		"systemctl enable --now sonic-operator-host-recovery.timer", "systemctl restart sonic-operator-switchlet.service"}
	last := -1
	for _, c := range order {
		at := strings.Index(calls, c)
		if at <= last {
			t.Fatalf("%q is missing or out of order:\n%s", c, calls)
		}
		last = at
	}

	before, _ := os.Stat(h.path(testSwitchletPath))
	if err := os.Remove(h.path("calls")); err != nil {
		t.Fatal(err)
	}
	// Installed artifacts are not downloaded again.
	h.served = nil
	if out, err := h.run(); err != nil {
		t.Fatalf("second run failed: %v: %s", err, out)
	}
	after, _ := os.Stat(h.path(testSwitchletPath))
	if !os.SameFile(before, after) || strings.Contains(h.calls(), "restart") {
		t.Errorf("the second run replaced or restarted something:\n%s", h.calls())
	}
	if left, _ := filepath.Glob(h.path("var/lib/sonic-operator/ztp-install.*")); len(left) != 0 {
		t.Errorf("staging directories left: %v", left)
	}
}

// Artifacts on a server with a certificate of a private CA are downloaded with
// the CA bundle of the provisioning server, in addition to the system's.
func TestGeneratedScriptDownloadsWithTheServerCA(t *testing.T) {
	toPEM := func(c *x509.Certificate) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	other := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	for name, tc := range map[string]struct {
		bundle, system func(server string) string
		ok             bool
	}{
		"CA of the server":      {bundle: func(s string) string { return s }, ok: true},
		"CA only in the system": {bundle: func(string) string { return other }, system: func(s string) string { return s }, ok: true},
		"unrelated CA":          {bundle: func(string) string { return other }},
		"no CA":                 {bundle: func(string) string { return "" }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newZTPHost(t)
			srv := httptest.NewUnstartedServer(h.server.Config.Handler)
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.StartTLS()
			t.Cleanup(srv.Close)
			h.server = srv
			h.setArtifacts("v1")
			server := toPEM(srv.Certificate())
			h.serverURL, h.serverCA = "https://provisioning.example", []byte(tc.bundle(server))
			if tc.system != nil {
				h.write("etc/ssl/certs/ca-certificates.crt", tc.system(server), 0o644)
			}
			out, err := h.run()
			if !tc.ok {
				if err == nil || !strings.Contains(out, "its certificate is not trusted") || !h.missing(testSwitchletPath) || !h.missing(testBootstrap) {
					t.Fatalf("error %v, want a refused download:\n%s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("script failed: %v: %s", err, out)
			}
			var b enrollment.Bootstrap
			if err := json.Unmarshal([]byte(h.read(testBootstrap)), &b); err != nil {
				t.Fatal(err)
			}
			if b.EnrollCABundle != string(h.serverCA) || b.APIServerCABundle != "" || b.EnrollURL != h.serverURL+enrollment.EnrollPath {
				t.Errorf("bootstrap %+v", b)
			}
		})
	}
}

// A trace of the script (bash -x) does not show the token either.
func TestGeneratedScriptTraceHidesTheToken(t *testing.T) {
	h := newZTPHost(t)
	out, err := h.run("-x")
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	_, script := h.script()
	at := strings.LastIndex(script, "printf '%s' '")
	blob := script[at+len("printf '%s' '"):]
	blob = blob[:strings.Index(blob, "'")]
	if raw, err := base64.StdEncoding.DecodeString(blob); err != nil || !strings.Contains(string(raw), testJoinToken) {
		t.Fatalf("the last encoded value is not the bootstrap: %v", err)
	}
	if strings.Contains(out, blob[:60]) {
		t.Error("the trace shows the encoded bootstrap")
	}
}

// Every refusal leaves no trace of the installation: no binary, no unit, no
// bootstrap, and nothing downloaded was run unless its digest was right.
func TestGeneratedScriptRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*ztpHost)
		want    string
		ran     bool
	}{
		"wrong switchlet digest": {prepare: func(h *ztpHost) { h.served["/switchlet"] += "# changed\n" }, want: "it is not installed and was not run", ran: true},
		"wrong watchdog digest":  {prepare: func(h *ztpHost) { h.served["/watchdog"] += "# changed\n" }, want: "it is not installed and was not run"},
		"missing artifact":       {prepare: func(h *ztpHost) { delete(h.served, "/watchdog") }, want: "HTTP status 404"},
		"artifacts swapped": {prepare: func(h *ztpHost) {
			h.install.Switchlet, h.install.Watchdog = h.install.Watchdog, h.install.Switchlet
		}, want: "is not sonic-operator-host-recovery", ran: true},
		"other serial number": {prepare: func(h *ztpHost) { h.write("serial", "SN-2\n", 0o644) }, want: "the switch reports serial number SN-2"},
		"no serial number":    {prepare: func(h *ztpHost) { h.write("serial", "", 0o644) }, want: "cannot read the switch's serial number"},
		"SwitchArtifact installation": {prepare: func(h *ztpHost) { h.write("host/sonic-operator-host-bootstrap/owner.json", "{}", 0o600) },
			want: "a SwitchArtifact installed the switchlet"},
		"foreign switchlet": {prepare: func(h *ztpHost) { h.write(testSwitchletPath, "foreign", 0o755) }, want: "was not installed by this script", ran: true},
		"foreign recovery configuration": {prepare: func(h *ztpHost) { h.write("etc/sonic/sonic-operator-host-recovery.json", "{}", 0o600) },
			want: "was not installed by this script", ran: true},
		"journal that is not private": {prepare: func(h *ztpHost) {
			h.write("host/sonic-operator-network-journal/x", "", 0o600)
		}, want: "sonic-operator-network-journal must be a directory owned by root with mode 0700", ran: true},
		"host settings without a profile": {prepare: func(h *ztpHost) { h.install.WriteCeiling = "base,network,host" }, want: "remove host from --switchlet-write-ceiling"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newZTPHost(t)
			tc.prepare(h)
			switchlet, _ := os.ReadFile(h.path(testSwitchletPath))
			out, err := h.run()
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "run the script again once fixed") {
				t.Fatalf("error %v, want a refusal containing %q:\n%s", err, tc.want, out)
			}
			if got, _ := os.ReadFile(h.path(testSwitchletPath)); string(got) != string(switchlet) {
				t.Error("the switchlet binary changed")
			}
			for _, p := range []string{testWatchdogPath, testUnitPath, testBootstrap} {
				if !h.missing(p) {
					t.Errorf("%s was written", p)
				}
			}
			if h.missing("ran") == tc.ran {
				t.Errorf("a downloaded program ran: %v, want %v", !tc.ran, tc.ran)
			}
			if data, _ := os.ReadFile(h.path("ran")); name == "wrong switchlet digest" && strings.Contains(string(data), "switchlet") {
				t.Error("the artifact with the wrong digest ran")
			}
		})
	}
}

// Without a working watchdog the switchlet is not started and the switch
// does not enroll.
func TestGeneratedScriptStopsWithoutAWorkingWatchdog(t *testing.T) {
	h := newZTPHost(t)
	h.write("watchdog-fails", "", 0o600)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "does not complete a pass") {
		t.Fatalf("error %v:\n%s", err, out)
	}
	if !h.missing(testSwitchletPath) || !h.missing(testUnitPath) || !h.missing(testBootstrap) || strings.Contains(h.calls(), "sonic-operator-switchlet.service") {
		t.Errorf("enrollment or the switchlet started:\n%s", h.calls())
	}
}

// A later run replaces what an earlier run installed, but only once no
// generation is in flight.
func TestGeneratedScriptReplacesItsOwnArtifacts(t *testing.T) {
	h := newZTPHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	old := h.switchlet
	h.setArtifacts("v2")
	for content, want := range map[string]string{
		`{"version":1,"entry":{"id":"x"}}`: "still in flight",
		`not json`:                         "cannot be read",
	} {
		h.write(testTxnDir+"/journal.json", content, 0o600)
		// MkdirAll and WriteFile keep the directory private.
		if out, err := h.run(); err == nil || !strings.Contains(out, want) {
			t.Fatalf("error %v, want %q:\n%s", err, want, out)
		}
		if h.read(testSwitchletPath) != old {
			t.Fatal("the switchlet was replaced while a generation was in flight")
		}
	}
	h.write(testTxnDir+"/journal.json", `{"version":1}`, 0o600)
	// A run that stops after the files were replaced leaves the restart to
	// the next one.
	h.write("enable-fails", "", 0o600)
	if out, err := h.run(); err == nil {
		t.Fatalf("the script ignored a failure of systemctl enable: %s", out)
	}
	if err := os.Remove(h.path("enable-fails")); err != nil {
		t.Fatal(err)
	}
	h.write("calls", "", 0o600)
	if out, err := h.run(); err != nil {
		t.Fatalf("upgrade failed: %v: %s", err, out)
	}
	if !strings.Contains(h.calls(), "systemctl restart sonic-operator-switchlet.service") {
		t.Errorf("the old switchlet keeps running after an interrupted upgrade:\n%s", h.calls())
	}
	if h.read(testSwitchletPath) != h.switchlet || h.read(testWatchdogPath) != h.watchdog {
		t.Error("the artifacts were not replaced")
	}
}

// The profile of the switch's SONiC image is installed.
func TestGeneratedScriptInstallsTheHostProfile(t *testing.T) {
	h := newZTPHost(t)
	known, err := hostProfiles()
	if err != nil || len(known) == 0 {
		t.Fatalf("host profiles: %v, %v", known, err)
	}
	h.install.WriteCeiling = "base,network,host"
	_, script := h.script()
	sum := digestOf("build_version: test\n")
	if !strings.Contains(script, known[0].ImageSHA256+")") {
		t.Fatal("the script does not select a profile by image")
	}
	// The digest of a real sonic_version.yml cannot be made up: let the
	// script's first profile match the test's file.
	script = strings.Replace(script, known[0].ImageSHA256+")", strings.TrimPrefix(sum, "sha256:")+")", 1)
	h.write("ztp.sh", script, 0o600)
	cmd := exec.Command("bash", h.path("ztp.sh"))
	cmd.Env = append(os.Environ(), "PATH="+h.path("bin")+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	if got := digestOf(h.read("etc/sonic/sonic-operator-host-profile.json")); got != "sha256:"+known[0].SHA256 {
		t.Errorf("installed profile %s, want %s", got, known[0].SHA256)
	}
}

// The base configuration looks for the journal the switchlet writes.
func TestFRRModeCheckKnowsTheTransactionJournal(t *testing.T) {
	data, err := templateFS.ReadFile("templates/frr-mode.sh.gotmpl")
	if err != nil {
		t.Fatal(err)
	}
	if want := "JOURNAL = \"" + host.FleetTransactionJournalDir + "/journal.json\""; !strings.Contains(string(data), want) {
		t.Errorf("the template does not contain %s", want)
	}
}

// Only an enrolling switch gets the installation,
// and not one whose container already is the switchlet.
func TestSwitchletInstallSelection(t *testing.T) {
	h := newZTPHost(t)
	const marker = "sonic-operator-host-recovery.timer"
	h.sw.Spec.ProvisioningGeneration = 0
	if code, body := h.script(); code != http.StatusOK || strings.Contains(body, marker) {
		t.Errorf("a switch that does not enroll gets the switchlet (%d)", code)
	}
	h.sw.Spec.ProvisioningGeneration = 1
	h.sw.Spec.Containers = []networkingv1alpha1.Container{{Name: "switchlet", Image: "switchlet", Args: []string{"--switchlet"}}}
	if code, body := h.script(); code != http.StatusOK || strings.Contains(body, marker) || !strings.Contains(body, "already runs the switchlet") {
		t.Errorf("a second switchlet is installed next to a container (%d)", code)
	}
	h.sw.Spec.Containers = nil
	h.sw.Spec.SerialNumber = "bad serial"
	if code, body := h.script(); code != http.StatusInternalServerError || strings.Contains(body, testJoinToken) || !strings.Contains(body, "spec.serialNumber") {
		t.Errorf("unusable serial number: %d %s", code, body)
	}
}

func TestSwitchletInstallValidate(t *testing.T) {
	good := enrollment.SwitchletArtifact{URL: "https://files.example/a", Digest: digestOf("a")}
	valid := SwitchletInstall{Switchlet: good, Watchdog: good, WriteCeiling: DefaultSwitchletWriteCeiling}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*SwitchletInstall){
		"file URL":         func(i *SwitchletInstall) { i.Watchdog.URL = "file:///etc/passwd" },
		"password in URL":  func(i *SwitchletInstall) { i.Watchdog.URL = "https://u:secret@files.example/a" },
		"no digest":        func(i *SwitchletInstall) { i.Switchlet.Digest = "" },
		"observe-only":     func(i *SwitchletInstall) { i.WriteCeiling = "observe-only" },
		"unused group":     func(i *SwitchletInstall) { i.WriteCeiling = "base,network,artifacts" },
		"ceiling argument": func(i *SwitchletInstall) { i.WriteCeiling = "base,network --allow-artifacts" },
	} {
		i := valid
		change(&i)
		if err := i.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func unifiedHost(t *testing.T) *ztpHost {
	h := newZTPHost(t)
	h.sw.Spec.ProvisioningGeneration = 0
	h.sw.Spec.BaseConfiguration = &networkingv1alpha1.BaseConfiguration{FRRMode: networkingv1alpha1.FRRModeUnified}
	return h
}

// The FRR mode is set in the saved and the running configuration, and bgp is
// restarted once.
func TestGeneratedScriptSetsTheFRRMode(t *testing.T) {
	h := unifiedHost(t)
	if out, err := h.run(); err != nil {
		t.Fatalf("script failed: %v: %s", err, out)
	}
	for _, p := range []string{"etc/sonic/config_db.json", "live.json"} {
		if s := h.read(p); !strings.Contains(s, `"docker_routing_config_mode": "unified"`) || !strings.Contains(s, `"frr_mgmt_framework_config": "true"`) || !strings.Contains(s, "Ethernet0") {
			t.Errorf("%s: %s", p, s)
		}
	}
	// The mode stays once the switch has routing and has run its switchlet.
	h.write("live.json", strings.Replace(h.read("live.json"), `"PORT"`, `"BGP_GLOBALS": {"default": {"local_asn": "1"}}, "PORT"`, 1), 0o644)
	h.write(testTxnDir+"/journal.json", `{"version":1}`, 0o600)
	if out, err := h.run(); err != nil {
		t.Fatalf("second run failed: %v: %s", err, out)
	}
	if n := strings.Count(h.calls(), "systemctl restart bgp.service"); n != 1 {
		t.Errorf("bgp.service was restarted %d times, want once", n)
	}
}

// A switch that is already configured is refused before anything changes.
func TestGeneratedScriptKeepsForeignRouting(t *testing.T) {
	const routed = `{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}},"BGP_NEIGHBOR":{"10.0.0.1":{"asn":"65000"}}}`
	for name, tc := range map[string]struct {
		file, content, want string
	}{
		"running routing":  {"live.json", routed, "the running configuration already holds routing configuration (BGP_NEIGHBOR)"},
		"saved routing":    {"etc/sonic/config_db.json", routed, "the saved configuration already holds routing configuration (BGP_NEIGHBOR)"},
		"another mode":     {"live.json", `{"DEVICE_METADATA":{"localhost":{"docker_routing_config_mode":"split"}}}`, "docker_routing_config_mode to 'split'"},
		"ran a switchlet":  {testTxnDir + "/journal.json", `{"version":1}`, "applied only at first boot"},
		"unreadable state": {"live.json", "not json", "cannot read the running configuration"},
	} {
		t.Run(name, func(t *testing.T) {
			h := unifiedHost(t)
			h.write(tc.file, tc.content, 0o644)
			saved := h.read("etc/sonic/config_db.json")
			out, err := h.run()
			if err == nil || !strings.Contains(out, tc.want) || !strings.Contains(out, "Nothing was changed") {
				t.Fatalf("error %v, want %q:\n%s", err, tc.want, out)
			}
			if h.read("etc/sonic/config_db.json") != saved || h.calls() != "" || !h.missing(testBootstrap) {
				t.Errorf("the refused run changed something:\n%s", h.calls())
			}
		})
	}
}
