// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/host"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func hostSwitchConfig() *api.SwitchConfig {
	return &api.SwitchConfig{TypeMeta: metav1.TypeMeta{Kind: "SwitchConfig", APIVersion: api.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, UID: "uid-1", Generation: 5, ResourceVersion: "9"},
		Spec: api.SwitchConfigSpec{SchemaVersion: 1,
			System: &api.SwitchConfigSystem{
				FRRMode: "Unified",
				NTP:     &api.SystemNTP{Servers: []string{"192.0.2.123"}},
				SNMP: &api.SwitchConfigSNMP{Location: "rack 1", CommunitySecretKey: "snmp-community", Users: []api.SwitchConfigSNMPUser{
					{Name: "monitor", SecurityLevel: "authPriv", AuthProtocol: "SHA", AuthPasswordSecretKey: "snmp-monitor-auth", PrivProtocol: "AES", PrivPasswordSecretKey: "snmp-monitor-priv"},
				}},
			},
			Management: &api.SwitchConfigManagement{Interface: "eth0", RollbackSeconds: 120, Addresses: []api.ManagementAddress{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.1"}}},
		}}
}

func hostSecrets() *SecretValues {
	return &SecretValues{Version: "77", Values: map[string][]byte{
		"snmp-community": []byte("community-marker"), "snmp-monitor-auth": []byte("auth-marker-1"), "snmp-monitor-priv": []byte("priv-marker-1"),
	}}
}

func kindsOf(d *swtypes.SwitchConfigDelivery) []string {
	var out []string
	for _, e := range d.Entries {
		out = append(out, e.Network.Kind)
	}
	return out
}

// Owner and target do not depend on the SwitchConfig object or on its
// generation, so the switch's host record stays valid across both.
func TestTranslateHostOwnerIsStable(t *testing.T) {
	d, err := Translate(hostSwitchConfig(), 0, hostSecrets())
	if err != nil {
		t.Fatal(err)
	}
	if got := kindsOf(d); !slices.Equal(got, []string{"System", "Management"}) {
		t.Fatalf("entries %v", got)
	}
	later := hostSwitchConfig()
	later.UID, later.Generation = "uid-2", 1
	d2, err := Translate(later, 0, hostSecrets())
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range d.Entries {
		q, err := host.DecodeRequest(e.Network.Spec)
		if err != nil {
			t.Fatalf("%s: the switchlet refuses the request: %v", e.Source, err)
		}
		q2, _ := host.DecodeRequest(d2.Entries[i].Network.Spec)
		if q.Owner != e.Network.OwnerID || !strings.HasPrefix(q.Owner, OwnerPrefix) || q.Owner != q2.Owner || q.Target != q2.Target {
			t.Fatalf("%s: owner %q/%q target %q/%q", e.Source, q.Owner, q2.Owner, q.Target, q2.Target)
		}
		if !slices.Contains(d.Ownership.Claims, swtypes.ClaimID(e.Network.Kind, q.Owner)) || slices.Contains(d.Ownership.Claims, swtypes.KindClaim(e.Network.Kind)) {
			t.Fatalf("%s: claims %v", e.Source, d.Ownership.Claims)
		}
		if q.Kind == "System" && q.Revision != "5-secret-rv-77" {
			t.Fatalf("system revision %q", q.Revision)
		}
	}
}

func TestTranslateFRRModeAloneWritesNothing(t *testing.T) {
	sc := hostSwitchConfig()
	sc.Spec.System, sc.Spec.Management = &api.SwitchConfigSystem{FRRMode: "Unified"}, nil
	d, err := Translate(sc, 0, nil)
	if err != nil || len(d.Entries) != 0 {
		t.Fatalf("%+v %v", d, err)
	}
}

// A refusal names what is wrong, and never a Secret value.
func TestTranslateHostErrorsCarryNoValues(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mod        func(*api.SwitchConfig, *SecretValues)
	}{
		{"missing key", `"snmp-monitor-priv"`, func(_ *api.SwitchConfig, s *SecretValues) { delete(s.Values, "snmp-monitor-priv") }},
		{"empty community", `"snmp-community"`, func(_ *api.SwitchConfig, s *SecretValues) { s.Values["snmp-community"] = nil }},
		{"invalid passphrase", "spec.system", func(_ *api.SwitchConfig, s *SecretValues) {
			s.Values["snmp-monitor-auth"] = []byte("auth marker with spaces")
		}},
		{"gateway outside the prefix", "spec.management", func(sc *api.SwitchConfig, _ *SecretValues) {
			sc.Spec.Management.Addresses[0].Gateway = "198.51.100.1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, secrets := hostSwitchConfig(), hostSecrets()
			tc.mod(sc, secrets)
			_, err := Translate(sc, 0, secrets)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s named: %v", tc.want, err)
			}
			if strings.Contains(err.Error(), "marker") {
				t.Fatalf("the error carries a Secret value: %v", err)
			}
		})
	}
}

// The diff report goes into the status of the SwitchCommand, which more
// people can read than the Secret.
func TestTranslatedCredentialsAreRedactedInADiff(t *testing.T) {
	d, err := Translate(hostSwitchConfig(), 0, hostSecrets())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(d.Entries[0].Network.Spec), "auth-marker-1") {
		t.Fatal("the system entry does not carry the credentials the switchlet needs")
	}
	for _, e := range d.Entries {
		if out := string(switchcommand.Redact(e.Network.Spec)); strings.Contains(out, "marker") {
			t.Fatalf("%s: a credential in the diff: %s", e.Source, out)
		}
	}
}

func TestTranslatePorts(t *testing.T) {
	sc := vlanSwitchConfig()
	sc.Spec.Ports[0].AdminState = api.AdminStateDown
	sc.Spec.Ports[0].MTU = ptrTo(uint32(9100))
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Ethernet8 is listed for its VLAN only: no Port entry owns it.
	if got := kindsOf(d); got[0] != "Port" || slices.Contains(got[1:], "Port") {
		t.Fatalf("entries %v", got)
	}
	var got map[string]any
	if err := json.Unmarshal(d.Entries[0].Network.Spec, &got); err != nil {
		t.Fatal(err)
	}
	if got["nativeName"] != "Ethernet0" || got["managedAdminState"] != "down" || got["mtu"] != float64(9100) || got["managementPolicy"] != "Manage" {
		t.Fatalf("%v", got)
	}
	sc.Spec.Ports[0].AdminState = ""
	if d, err = Translate(sc, 0, nil); err != nil || strings.Contains(string(d.Entries[0].Network.Spec), "dminState") {
		t.Fatalf("an unmanaged admin state is sent: %s %v", d.Entries[0].Network.Spec, err)
	}
	sc.Spec.Ports[0].AdminState = "Sideways"
	if _, err := Translate(sc, 0, nil); err == nil {
		t.Fatal("an unknown admin state was accepted")
	}
}

func TestForeignClaimsIncludePortsAndHostKinds(t *testing.T) {
	got := ForeignClaims([]string{"Port/uid", "Management/uid", "System/uid", "System/" + OwnerID("System", "system"), "Port/*"})
	if !slices.Equal(got, []string{"Management/uid", "Port/uid", "System/uid"}) {
		t.Fatalf("%v", got)
	}
}

// modeApplier is a switch configured for one routing mode.
type modeApplier struct {
	recordingApplier
	mode string
	err  error
}

func (a *modeApplier) RoutingMode(context.Context) (string, error) { return a.mode, a.err }

// The mode is checked before anything is applied, and a mismatch is refused
// without a transaction, so that the generation is not latched.
func TestSyncChecksTheRoutingMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		err     error
		applied bool
		reason  string
		retry   time.Duration
	}{
		{name: "same mode", mode: "Unified", applied: true, reason: ReasonApplied},
		{name: "other mode", mode: "Traditional", reason: ReasonRoutingModeMismatch, retry: 5 * time.Minute},
		{name: "inconsistent", mode: "", reason: ReasonRoutingModeMismatch, retry: 5 * time.Minute},
		{name: "unreadable", err: errors.New("redis"), retry: retryBackoff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := newTestCA(t)
			creds, err := OpenCredentials(credentialDir(t))
			if err != nil {
				t.Fatal(err)
			}
			key, _ := creds.Key()
			if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), testUser); err != nil {
				t.Fatal(err)
			}
			sc := hostSwitchConfig()
			f := newFakeAPI(t, ca, sc)
			a := &modeApplier{mode: tc.mode, err: tc.err}
			s, err := New(Config{Endpoint: f.endpoint(), Credentials: creds, Name: "leaf1", Username: testUser, Applier: a, Logf: t.Logf, RequestTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			s.clients.core = fake.NewClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, ResourceVersion: "77"}, Data: hostSecrets().Values})
			if err := s.informer.GetStore().Add(sc.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			if retry := s.Sync(t.Context()); retry != tc.retry {
				t.Errorf("retry %s, want %s", retry, tc.retry)
			}
			if got := len(a.deliveries()) > 0; got != tc.applied {
				t.Fatalf("applied %v, want %v", got, tc.applied)
			}
			f.mu.Lock()
			lastPatch := f.lastPatch
			f.mu.Unlock()
			var patched api.SwitchConfig
			if len(lastPatch) > 0 {
				if err := json.Unmarshal(lastPatch, &patched); err != nil {
					t.Fatal(err)
				}
			}
			c := meta.FindStatusCondition(patched.Status.Conditions, api.SwitchConfigConditionConfigured)
			if tc.reason == "" {
				if c != nil {
					t.Fatalf("reported although the mode is not known: %+v", c)
				}
				return
			}
			if c == nil || c.Reason != tc.reason {
				t.Fatalf("condition %+v, want reason %s", c, tc.reason)
			}
			if tc.applied {
				return
			}
			if patched.Status.FailedGeneration != 0 || patched.Status.AppliedGeneration != 0 {
				t.Fatalf("a refused generation is reported as tried: %+v", patched.Status)
			}
			// The same generation is applied once the switch has the mode.
			a.mode = "Unified"
			s.Sync(t.Context())
			if len(a.deliveries()) != 1 {
				t.Fatalf("%d deliveries after the mode was corrected", len(a.deliveries()))
			}
		})
	}
}

// The syslog servers, the DNS servers and the time zone reach the switch's
// request, also without NTP and SNMP.
func TestTranslateSystemServices(t *testing.T) {
	sc := hostSwitchConfig()
	sc.Spec.Management = nil
	sc.Spec.System = &api.SwitchConfigSystem{
		Syslog:   &api.SystemSyslog{Servers: []api.SystemSyslogServer{{Address: "192.0.2.10", Port: 1514, Protocol: "tcp", Severity: "warn"}}},
		DNS:      &api.SystemDNS{Servers: []string{"192.0.2.53"}, ReplaceDHCP: true},
		TimeZone: "Europe/Berlin",
	}
	d, err := Translate(sc, 0, nil)
	if err != nil || len(d.Entries) != 1 {
		t.Fatalf("%+v %v", d, err)
	}
	q, err := host.DecodeRequest(d.Entries[0].Network.Spec)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(q.System)
	if want := `{"syslog":{"servers":[{"address":"192.0.2.10","port":1514,"protocol":"tcp","severity":"warn"}]},"dns":{"servers":["192.0.2.53"],"replaceDHCP":true},"timeZone":"Europe/Berlin"}`; string(got) != want {
		t.Fatalf("%s", got)
	}
	if !slices.Contains(Driver.Capabilities, api.SwitchConfigCapabilitySystemServices) {
		t.Fatal("the switchlet does not report the capability")
	}
}
