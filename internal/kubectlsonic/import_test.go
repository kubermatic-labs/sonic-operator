// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
)

// The plugin has a manifest for every kind a switch reports.
func TestImportKinds(t *testing.T) {
	imported := sonic.ImportedKinds()
	if len(imported) != len(importKinds) {
		t.Errorf("the switch reports %d kinds, the plugin knows %d", len(imported), len(importKinds))
	}
	for _, kind := range imported {
		if _, ok := importKinds[kind]; !ok {
			t.Errorf("the plugin does not know %s", kind)
		}
	}
}

// The shipped role for an import grants listing every kind that the import
// lists, and nothing else.
func TestImportReadRole(t *testing.T) {
	config := filepath.Join("..", "..", "config")
	crds, err := filepath.Glob(filepath.Join(config, "crd", "bases", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	resources := map[string]string{}
	for _, file := range crds {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(data, crd); err != nil {
			t.Fatal(err)
		}
		resources[crd.Spec.Names.Kind] = crd.Spec.Names.Plural
	}
	var want []string
	for kind := range importKinds {
		want = append(want, resources[importAPIKind(kind)])
	}
	slices.Sort(want)
	data, err := os.ReadFile(filepath.Join(config, "rbac", "kubectl_sonic_import_read_role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.UnmarshalStrict(data, role); err != nil {
		t.Fatal(err)
	}
	if rules := []rbacv1.PolicyRule{{APIGroups: []string{api.GroupVersion.Group}, Resources: want, Verbs: []string{"list"}}}; !reflect.DeepEqual(role.Rules, rules) {
		t.Errorf("%s has the rules\n%v, an import needs\n%v", role.Name, role.Rules, rules)
	}
}

func importObject(kind, spec string, rows ...string) switchcommand.ImportObject {
	o := switchcommand.ImportObject{Kind: kind, Spec: json.RawMessage(spec)}
	for _, r := range rows {
		o.Rows = append(o.Rows, switchcommand.ImportRow{Key: r, Fields: []string{"f@", "NULL"}})
	}
	return o
}

func existingObject(apiKind, name, spec string) unstructured.Unstructured {
	u := unstructured.Unstructured{Object: map[string]any{"apiVersion": api.GroupVersion.String(), "kind": apiKind, "metadata": map[string]any{"name": name}}}
	m := map[string]any{}
	if err := json.Unmarshal([]byte(spec), &m); err != nil {
		panic(err)
	}
	u.Object["spec"] = m
	return u
}

func importOptions(existing ...unstructured.Unstructured) ImportOptions {
	return ImportOptions{Switch: "leaf", SwitchUID: "uid-leaf", SecretNamespace: "ops",
		Existing: func(kind string) ([]unstructured.Unstructured, error) {
			var out []unstructured.Unstructured
			for _, e := range existing {
				if e.GetKind() == kind {
					out = append(out, e)
				}
			}
			return out, nil
		},
		Check: func(*unstructured.Unstructured, bool) error { return nil }}
}

func importNamesOf(res *ImportResult) []string {
	var out []string
	for _, o := range res.Objects {
		out = append(out, o.GetKind()+"/"+o.GetName())
	}
	return out
}

func manifests(t *testing.T, o ImportOptions, objects ...switchcommand.ImportObject) *ImportResult {
	t.Helper()
	res, err := ImportManifests(&switchcommand.ImportReport{Objects: objects}, o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Names are legal, tell what the object is about, and are distinct.
func TestImportNames(t *testing.T) {
	long := importOptions()
	long.Switch = strings.Repeat("a", 250)
	objects := []switchcommand.ImportObject{
		importObject("VRF", `{"name":"VrfBlue"}`), importObject("VRF", `{"name":"Vrf-red"}`), importObject("VRF", `{"name":"Vrf_red"}`),
		importObject("StaticRoute", `{"prefix":"10.1.0.0/16"}`), importObject("StaticRoute", `{"vrf":"VrfBlue","prefix":"2001:db8::/32"}`),
		importObject("System", `{}`),
	}
	res := manifests(t, importOptions(), objects...)
	got := importNamesOf(res)
	if got[0] != "SwitchVRF/leaf-vrf-vrfblue" || got[3] != "SwitchStaticRoute/leaf-route-default-10-1-0-0-16" || got[4] != "SwitchStaticRoute/leaf-route-vrfblue-2001-db8---32" || got[5] != "SwitchSystem/leaf-system" {
		t.Fatalf("%q", got)
	}
	if !strings.HasPrefix(got[1], "SwitchVRF/leaf-vrf-vrf-red-") || !strings.HasPrefix(got[2], "SwitchVRF/leaf-vrf-vrf-red-") || got[1] == got[2] {
		t.Fatalf("names that would be the same: %q", got)
	}
	// The name belongs to an object of another switch.
	other := existingObject("SwitchVRF", "leaf-vrf-vrfblue", `{"switchRef":{"name":"other"},"name":"VrfBlue"}`)
	if got := importNamesOf(manifests(t, importOptions(other), objects[0])); len(got) != 1 || !strings.HasPrefix(got[0], "SwitchVRF/leaf-vrf-vrfblue-") {
		t.Fatalf("a name that is taken: %q", got)
	}
	for _, o := range append(res.Objects, manifests(t, long, objects...).Objects...) {
		if errs := validation.IsDNS1123Subdomain(o.GetName()); len(errs) > 0 {
			t.Errorf("%s: %v", o.GetName(), errs)
		}
	}
}

// What an object of the switch describes is named and not printed, whatever
// its policy. A SwitchInterface is printed only as the manager created it.
func TestImportExisting(t *testing.T) {
	vrf := importObject("VRF", `{"name":"VrfBlue"}`)
	peer := importObject("BGPPeer", `{"address":"2001:db8::1","vrf":"default"}`)
	for name, tc := range map[string]struct {
		object   switchcommand.ImportObject
		existing unstructured.Unstructured
	}{
		"managed":        {vrf, existingObject("SwitchVRF", "mine", `{"switchRef":{"name":"leaf"},"name":"VrfBlue","managementPolicy":"Manage"}`)},
		"observing":      {vrf, existingObject("SwitchVRF", "mine", `{"switchRef":{"name":"leaf"},"name":"VrfBlue"}`)},
		"another form":   {peer, existingObject("SwitchBGPPeer", "mine", `{"switchRef":{"name":"leaf"},"address":"2001:DB8:0::1"}`)},
		"one per switch": {importObject("System", `{"ntp":{}}`), existingObject("SwitchSystem", "mine", `{"switchRef":{"name":"leaf"},"snmp":{}}`)},
	} {
		res := manifests(t, importOptions(tc.existing), tc.object)
		if len(res.Objects) != 0 || len(res.Existing) != 1 || res.Existing[0].Name != "mine" {
			t.Errorf("%s: %q, existing %+v", name, importNamesOf(res), res.Existing)
		}
	}

	port := importObject("Port", `{"nativeName":"Ethernet0","mtu":9100}`, "PORT|Ethernet0")
	iface := func(edit func(u *unstructured.Unstructured)) unstructured.Unstructured {
		u := existingObject("SwitchInterface", "leaf-eth0", `{"switchRef":{"name":"leaf"},"handle":"eth0","nativeName":"Ethernet0","adminState":"Up"}`)
		controller := true
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: &controller}})
		edit(&u)
		return u
	}
	spec := func(field string, value any) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, value, "spec", field) }
	}
	res := manifests(t, importOptions(iface(func(*unstructured.Unstructured) {})), port)
	if got := importNamesOf(res); !slices.Equal(got, []string{"SwitchInterface/leaf-eth0"}) {
		t.Fatalf("%q", got)
	}
	if s := res.Objects[0].Object["spec"].(map[string]any); s["handle"] != "eth0" || s["managementPolicy"] != "Observe" || s["adminState"] != nil {
		t.Fatalf("%v", s)
	}
	for name, edit := range map[string]func(*unstructured.Unstructured){
		"managed":  spec("managementPolicy", "Manage"),
		"declares": spec("fec", "rs"),
		"annotated": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{"sonic.k8c.io/manage-admin-state": "true"})
		},
		"deleted":       func(u *unstructured.Unstructured) { now := metav1.Now(); u.SetDeletionTimestamp(&now) },
		"another owner": func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) },
	} {
		if res := manifests(t, importOptions(iface(edit)), port); len(res.Objects) != 0 || len(res.Existing) != 1 {
			t.Errorf("%s: printed %q", name, importNamesOf(res))
		}
	}
	res = manifests(t, importOptions(), port)
	if len(res.Objects) != 0 || len(res.Gaps) != 1 || res.Gaps[0].Table != "PORT" || !slices.Equal(res.Gaps[0].Fields, []string{"f"}) {
		t.Fatalf("a port without a SwitchInterface: %+v", res)
	}
}

// References follow the names of the objects, printed or existing; an object
// whose reference is not printed is not printed either.
func TestImportMappingReferences(t *testing.T) {
	vni := importObject("VLANVNI", `{"tunnel":"vtep1","vlanID":10}`, "VXLAN_TUNNEL_MAP|vtep1|m")
	evpn := importObject("EVPN", `{"tunnel":"vtep1","mappingRefs":[{"name":"vlan-10"}]}`, "BGP_GLOBALS_AF|default|l2vpn_evpn")
	ref := func(res *ImportResult) any {
		refs, _, _ := unstructured.NestedSlice(res.Objects[len(res.Objects)-1].Object, "spec", "mappingRefs")
		return refs[0].(map[string]any)["name"]
	}
	if res := manifests(t, importOptions(), vni, evpn); len(res.Objects) != 2 || ref(res) != "leaf-vni-10" {
		t.Fatalf("%q", importNamesOf(res))
	}
	mine := existingObject("SwitchVLANVNI", "tenant", `{"switchRef":{"name":"leaf"},"tunnel":"vtep1","vlanID":10}`)
	if res := manifests(t, importOptions(mine), vni, evpn); len(res.Objects) != 1 || ref(res) != "tenant" {
		t.Fatalf("%q", importNamesOf(res))
	}
	o := importOptions()
	o.Check = func(obj *unstructured.Unstructured, _ bool) error {
		if obj.GetKind() == "SwitchVLANVNI" {
			return importRefusal{errors.New("not valid")}
		}
		return nil
	}
	if res := manifests(t, o, vni, evpn); len(res.Objects) != 0 || len(res.Gaps) != 2 || !strings.Contains(res.Gaps[0].Reason, "not valid") || !strings.Contains(res.Gaps[1].Reason, "vlan-10") {
		t.Fatalf("%+v", res)
	}
}

func TestImportNeedsMore(t *testing.T) {
	mlag := importObject("MLAG", `{"domainID":1}`, "MCLAG_DOMAIN|1")
	if res := manifests(t, importOptions(), mlag); len(res.Objects) != 0 || len(res.Gaps) != 1 || !strings.Contains(res.Gaps[0].Reason, "--mlag-peer") {
		t.Fatalf("%+v", res)
	}
	o := importOptions()
	o.MLAGPeer = "leaf-b"
	res := manifests(t, o, mlag)
	if got, _, _ := unstructured.NestedString(res.Objects[0].Object, "spec", "peerSwitchRef", "name"); got != "leaf-b" {
		t.Fatalf("%q", got)
	}
	system := importObject("System", `{"snmp":{"location":"x"}}`)
	system.SNMPCommunity = true
	res = manifests(t, importOptions(), system)
	if got, _, _ := unstructured.NestedStringMap(res.Objects[0].Object, "spec", "snmp", "communitySecretRef"); got["namespace"] != "ops" || got["name"] != "leaf-snmp" || got["key"] != "community" || res.CommunitySecret != "ops/leaf-snmp" {
		t.Fatalf("%v %q", got, res.CommunitySecret)
	}
	// Escaping would change the value, and printing it would drive a terminal.
	res = manifests(t, importOptions(), importObject("System", `{"snmp":{"location":"a\u202eb"}}`, "SNMP|LOCATION"))
	if len(res.Objects) != 0 || len(res.Gaps) != 1 {
		t.Fatalf("%+v", res)
	}
	if _, err := ImportManifests(&switchcommand.ImportReport{Objects: []switchcommand.ImportObject{importObject("New", `{}`)}}, importOptions()); err == nil {
		t.Fatal("a kind that the plugin does not know")
	}
}

// importCluster is a cluster with a connected leaf whose switch answers an
// Import with the given status.
func importCluster(t *testing.T, funcs interceptor.Funcs, status api.SwitchCommandStatus, capabilities ...string) client.Client {
	t.Helper()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"}, Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Version: "v0", Capabilities: capabilities}}}
	c := fakeClient(t, leaf(), sc).(client.WithWatch)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			cmd := &api.SwitchCommand{}
			if c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd) == nil && cmd.Spec.Request != nil && cmd.Status.RequestID != cmd.Spec.Request.ID {
				cmd.Status = status
				cmd.Status.RequestID, cmd.Status.Command = cmd.Spec.Request.ID, cmd.Spec.Request.Command
				_ = c.Status().Update(ctx, cmd)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return interceptor.NewClient(c, funcs)
}

func runImport(t *testing.T, c client.Client, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := NewCommand(&Options{Client: c, Out: &out, PollInterval: 5 * time.Millisecond})
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"import", "leaf"}, args...))
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

func succeeded(t *testing.T, r *switchcommand.ImportReport) api.SwitchCommandStatus {
	t.Helper()
	raw, err := switchcommand.EncodeImport(r, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return api.SwitchCommandStatus{Phase: api.SwitchCommandSucceeded, Output: string(raw)}
}

// Manifests go to stdout and everything else to stderr, and no object is
// created.
func TestImportCommandOutput(t *testing.T) {
	st := succeeded(t, &switchcommand.ImportReport{
		Objects: []switchcommand.ImportObject{importObject("VRF", `{"name":"VrfBlue"}`), importObject("VLAN", `{"vlanID":10}`)},
		Gaps:    []switchcommand.ImportGap{{Table: "SYSLOG_SERVER", Keys: []string{"192.0.2.1", "a\x1b[2J"}, Fields: []string{"severity"}, Reason: "no kind"}, {Table: "SNMP_USER", Withheld: 2, Reason: "secret"}}})
	c := importCluster(t, interceptor.Funcs{}, st, api.SwitchConfigCapabilityImport)
	stdout, stderr, err := runImport(t, c)
	if err != nil {
		t.Fatal(err)
	}
	const want = `apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: leaf-vrf-vrfblue
spec:
  managementPolicy: Observe
  name: VrfBlue
  switchRef:
    name: leaf
---
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: leaf-vlan-10
spec:
  managementPolicy: Observe
  switchRef:
    name: leaf
  vlanID: 10
`
	if stdout != want {
		t.Fatalf("stdout:\n%s", stdout)
	}
	for _, s := range []string{"2 objects printed", "SYSLOG_SERVER|192.0.2.1, SYSLOG_SERVER|a", ": severity\n    no kind", "SNMP_USER (2 rows, keys withheld)"} {
		if !strings.Contains(stderr, s) {
			t.Errorf("stderr has no %q:\n%s", s, stderr)
		}
	}
	if strings.Contains(stderr, "\x1b") {
		t.Error("stderr drives the terminal")
	}
	vlans := &api.SwitchVLANList{}
	if err := c.List(t.Context(), vlans); err != nil || len(vlans.Items) != 0 {
		t.Fatalf("created %d objects, %v", len(vlans.Items), err)
	}
}

// Without everything that the import has to know, it prints nothing.
func TestImportCommandRefuses(t *testing.T) {
	ok := succeeded(t, &switchcommand.ImportReport{Objects: []switchcommand.ImportObject{importObject("VRF", `{"name":"VrfBlue"}`)}})
	truncated := ok
	truncated.OutputTruncated = true
	group := schema.GroupResource{Group: api.GroupVersion.Group, Resource: "switchvrfs"}
	for name, tc := range map[string]struct {
		funcs        interceptor.Funcs
		status       api.SwitchCommandStatus
		capabilities []string
		args         []string
		want         string
	}{
		"an older switchlet": {status: ok, capabilities: []string{"vrf"}, want: "--switchlet-commands"},
		"a refusal of the switch": {status: api.SwitchCommandStatus{Phase: api.SwitchCommandRefused, Reason: api.SwitchCommandReasonTransactionInFlight, Message: "in flight"},
			capabilities: []string{api.SwitchConfigCapabilityImport}, want: "in flight"},
		"a report that was cut": {status: truncated, capabilities: []string{api.SwitchConfigCapabilityImport}, want: "--switchlet-command-output-bytes"},
		"another format": {status: api.SwitchCommandStatus{Phase: api.SwitchCommandSucceeded, Output: `{"version":2}`},
			capabilities: []string{api.SwitchConfigCapabilityImport}, want: "format 2"},
		"a peer that is not there": {status: ok, capabilities: []string{api.SwitchConfigCapabilityImport}, args: []string{"--mlag-peer", "nobody"}, want: "--mlag-peer"},
		"itself as the peer":       {status: ok, capabilities: []string{api.SwitchConfigCapabilityImport}, args: []string{"--mlag-peer", "leaf"}, want: "--mlag-peer"},
		"no right to list": {status: ok, capabilities: []string{api.SwitchConfigCapabilityImport}, want: "cannot list the SwitchVRF objects",
			funcs: interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if list.GetObjectKind().GroupVersionKind().Kind == "SwitchVRFList" {
					return apierrors.NewForbidden(group, "", errors.New("no"))
				}
				return c.List(ctx, list, opts...)
			}}},
		"an object that appeared meanwhile": {status: ok, capabilities: []string{api.SwitchConfigCapabilityImport}, want: "run it again",
			funcs: interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, dry := obj.(*unstructured.Unstructured); dry {
					return apierrors.NewAlreadyExists(group, obj.GetName())
				}
				return c.Create(ctx, obj, opts...)
			}}},
	} {
		stdout, _, err := runImport(t, importCluster(t, tc.funcs, tc.status, tc.capabilities...), tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || stdout != "" {
			t.Errorf("%s: stdout %q, error %v", name, stdout, err)
		}
	}
	if _, _, err := runImport(t, fakeClient(t, leaf())); err == nil || !strings.Contains(err.Error(), "has not reported yet") {
		t.Errorf("a switch that has not reported: %v", err)
	}
	if _, err := plugin(t.Context(), fakeClient(t, leaf()), time.Now(), false, "run", "leaf", "Import"); err == nil || !strings.Contains(err.Error(), "kubectl sonic import") {
		t.Errorf("run: %v", err)
	}
}

// Whoever may not create the objects still gets the manifests, and is told
// that the cluster did not check them. An object that the cluster refuses is
// listed.
func TestImportCommandDryRun(t *testing.T) {
	st := succeeded(t, &switchcommand.ImportReport{Objects: []switchcommand.ImportObject{importObject("VRF", `{"name":"VrfBlue"}`, "VRF|VrfBlue"), importObject("VRF", `{"name":"VrfRed"}`, "VRF|VrfRed")}})
	group := schema.GroupResource{Group: api.GroupVersion.Group, Resource: "switchvrfs"}
	cluster := func(answer func(name string) error) client.Client {
		return importCluster(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, manifest := obj.(*unstructured.Unstructured); !manifest {
				return c.Create(ctx, obj, opts...)
			}
			o := &client.CreateOptions{}
			o.ApplyOptions(opts)
			if !slices.Equal(o.DryRun, []string{metav1.DryRunAll}) {
				return fmt.Errorf("%s is created without a dry run", obj.GetName())
			}
			return answer(obj.GetName())
		}}, st, api.SwitchConfigCapabilityImport)
	}
	stdout, stderr, err := runImport(t, cluster(func(string) error { return apierrors.NewForbidden(group, "", errors.New("no")) }))
	if err != nil || strings.Count(stdout, "kind: SwitchVRF") != 2 || !strings.Contains(stderr, "Not checked against the cluster") {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	stdout, stderr, err = runImport(t, cluster(func(name string) error {
		if name == "leaf-vrf-vrfred" {
			return apierrors.NewInvalid(schema.GroupKind{Group: api.GroupVersion.Group, Kind: "SwitchVRF"}, name, nil)
		}
		return nil
	}))
	if err != nil || strings.Contains(stdout, "VrfRed") || !strings.Contains(stdout, "VrfBlue") || !strings.Contains(stderr, "VRF|VrfRed: f\n    the cluster does not accept") {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
}

// An existing object is compared with what the switch reports: only names of
// fields, and only where the two do not mean the same.
func TestImportComparesExisting(t *testing.T) {
	type fields = []string
	system := importObject("System", `{"ntp":{"adminState":"enabled","servers":["192.0.2.1","192.0.2.2"]},"snmp":{"location":"here"}}`)
	community := system
	community.SNMPCommunity = true
	for name, tc := range map[string]struct {
		object   switchcommand.ImportObject
		existing string
		want     ImportExisting
	}{
		"the same, written differently": {
			importObject("BGPPeer", `{"address":"2001:db8::1","vrf":"default","remoteASN":65000,"maxPrefixes":1000,"importPrefixes":["192.0.2.0/24","198.51.100.0/24"]}`),
			`{"address":"2001:DB8:0::1","remoteASN":65000,"adminState":"Down","importPrefixes":["198.51.100.0/24","192.0.2.0/24"]}`, ImportExisting{}},
		"a default in a list": {importObject("StaticRoute", `{"prefix":"192.0.2.0/24","nextHops":[{"address":"198.51.100.1"}]}`),
			`{"prefix":"192.0.2.0/24","vrf":"default","nextHops":[{"address":"198.51.100.1","distance":1}]}`, ImportExisting{}},
		"another distance": {importObject("StaticRoute", `{"prefix":"192.0.2.0/24","nextHops":[{"address":"198.51.100.1"}]}`),
			`{"prefix":"192.0.2.0/24","nextHops":[{"address":"198.51.100.1","distance":5}]}`, ImportExisting{Differs: fields{"nextHops"}}},
		"members": {importObject("VLAN", `{"vlanID":10,"members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"}]}`),
			`{"vlanID":10,"reconcilePolicy":"Owned","deletionPolicy":"Delete"}`, ImportExisting{OnlySwitch: fields{"members"}}},
		"a zero is a value": {importObject("BufferProfile", `{"name":"p","dynamicThreshold":0}`), `{"name":"p"}`, ImportExisting{OnlySwitch: fields{"dynamicThreshold"}}},
		"only in the object": {importObject("Port", `{"nativeName":"Ethernet0","mtu":9100}`),
			`{"nativeName":"Ethernet0","handle":"eth0","adminState":"Up","mtu":1500,"fec":"rs"}`, ImportExisting{Differs: fields{"mtu"}, OnlyObject: fields{"fec"}}},
		"NTP servers": {system, `{"ntp":{"servers":["192.0.2.1"]},"snmp":{"location":"here"}}`, ImportExisting{Differs: fields{"ntp.servers"}}},
		"no SNMP":     {system, `{"ntp":{"servers":["192.0.2.2","192.0.2.1"]}}`, ImportExisting{OnlySwitch: fields{"snmp"}}},
		"a community that the object leaves out": {community, `{"ntp":{"servers":["192.0.2.2","192.0.2.1"]},"snmp":{"location":"here"}}`,
			ImportExisting{OnlySwitch: fields{importCommunityRef}}},
		"a community": {community, `{"ntp":{"servers":["192.0.2.2","192.0.2.1"]},"snmp":{"location":"here","communitySecretRef":{"name":"s"}}}`,
			ImportExisting{NotCompared: fields{importCommunityRef}}},
		"a community that the switch lacks": {system, `{"ntp":{"servers":["192.0.2.2","192.0.2.1"]},"snmp":{"location":"here","communitySecretRef":{"name":"s"}}}`,
			ImportExisting{OnlyObject: fields{importCommunityRef}}},
		"a MAC address": {importObject("Management", `{"interface":"eth0","addresses":[{"address":"192.0.2.10/24"}]}`),
			`{"interface":"eth0","mac":"02:00:00:00:00:01","addresses":[{"address":"192.0.2.10/24"}]}`, ImportExisting{NotCompared: fields{importMAC}}},
		"a MAC address and another address": {importObject("Management", `{"interface":"eth0","addresses":[{"address":"192.0.2.10/24"}]}`),
			`{"mac":"02:00:00:00:00:01","addresses":[{"address":"192.0.2.11/24"}]}`, ImportExisting{Differs: fields{"addresses"}, NotCompared: fields{importMAC}}},
		"a selector": {importObject("EVPN", `{"tunnel":"vtep1","adminState":"Up","mappingRefs":[{"name":"vlan-10"}]}`),
			`{"tunnel":"vtep1","mappingSelector":{"matchLabels":{"a":"b"}}}`, ImportExisting{OnlySwitch: fields{"adminState"}, NotCompared: fields{importMappingSelector}}},
	} {
		existing := existingObject(importAPIKind(tc.object.Kind), "mine", tc.existing)
		_ = unstructured.SetNestedField(existing.Object, "leaf", "spec", "switchRef", "name")
		_ = unstructured.SetNestedField(existing.Object, "Manage", "spec", "managementPolicy")
		tc.want.Kind, tc.want.Name, tc.want.Policy = existing.GetKind(), "mine", "Manage"
		res := manifests(t, importOptions(existing), tc.object)
		if len(res.Objects) != 0 || len(res.Existing) != 1 || !reflect.DeepEqual(res.Existing[0], tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, res.Existing, tc.want)
		}
	}

	// References are compared by the names that the mappings have in the
	// cluster.
	vni := importObject("VLANVNI", `{"tunnel":"vtep1","vlanID":10,"vni":100}`)
	evpn := importObject("EVPN", `{"tunnel":"vtep1","mappingRefs":[{"name":"vlan-10"}]}`)
	mine := existingObject("SwitchVLANVNI", "tenant", `{"switchRef":{"name":"leaf"},"tunnel":"vtep1","vlanID":10,"vni":100}`)
	for ref, same := range map[string]bool{"tenant": true, "other": false} {
		res := manifests(t, importOptions(mine, existingObject("SwitchEVPN", "mine", `{"switchRef":{"name":"leaf"},"tunnel":"vtep1","mappingRefs":[{"name":"`+ref+`"}]}`)), vni, evpn)
		if len(res.Existing) != 2 || !res.Existing[0].Same() || res.Existing[1].Same() != same {
			t.Errorf("a reference to %s: %+v", ref, res.Existing)
		}
	}
}

// importDefaults are the defaults of the CRDs, for every kind.
func TestImportDefaults(t *testing.T) {
	var walk func(node map[string]any, path string, out map[string]string)
	walk = func(node map[string]any, path string, out map[string]string) {
		if d, ok := node["default"]; ok {
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			out[path] = string(raw)
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(items, path+"[]", out)
		}
		properties, _ := node["properties"].(map[string]any)
		for name, p := range properties {
			sub := name
			if path != "" {
				sub = path + "." + name
			}
			walk(p.(map[string]any), sub, out)
		}
	}
	files, err := filepath.Glob("../../config/crd/bases/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]map[string]string{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(raw, crd); err != nil {
			t.Fatal(err)
		}
		text, err := json.Marshal(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"])
		if err != nil {
			t.Fatal(err)
		}
		node := map[string]any{}
		if err := json.Unmarshal(text, &node); err != nil {
			t.Fatal(err)
		}
		found[crd.Spec.Names.Kind] = map[string]string{}
		walk(node, "", found[crd.Spec.Names.Kind])
	}
	for kind := range importKinds {
		defaults, ok := found[importAPIKind(kind)]
		if !ok {
			t.Errorf("no CRD for %s", kind)
		}
		maps.DeleteFunc(defaults, func(path, _ string) bool {
			top, _, _ := strings.Cut(path, ".")
			return slices.Contains(slices.Concat(importNotOnSwitch[""], importNotOnSwitch[kind]), top)
		})
		if !maps.Equal(defaults, importDefaults[kind]) {
			t.Errorf("%s: the CRD has the defaults %v, importDefaults %v", kind, defaults, importDefaults[kind])
		}
	}
}

// The command says how an existing object differs, never claims to cover all when
// one exists, and warns of the kinds that declare a whole set.
func TestImportCommandExisting(t *testing.T) {
	system := importObject("System", `{"ntp":{"servers":["192.0.2.1","192.0.2.2"]}}`)
	st := succeeded(t, &switchcommand.ImportReport{Objects: []switchcommand.ImportObject{system}})
	const covers = "cover the whole running configuration"
	const wholeSet = "the switch refuses it with ForeignConflict and rolls the generation back; if it still\nholds the claim of such an object, it replaces its settings instead"
	c := importCluster(t, interceptor.Funcs{}, st, api.SwitchConfigCapabilityImport)
	_, stderr, err := runImport(t, c)
	if err != nil || !strings.Contains(stderr, covers) || !strings.Contains(stderr, "Set to Manage, SwitchSystem leaf-system must have everything") || !strings.Contains(stderr, wholeSet) {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for policy, warns := range map[api.NetworkManagementPolicy]bool{api.NetworkManagementPolicyObserve: true, api.NetworkManagementPolicyManage: false} {
		c := importCluster(t, interceptor.Funcs{}, st, api.SwitchConfigCapabilityImport)
		if err := c.Create(t.Context(), &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "leaf"}, ManagementPolicy: policy}, NTP: &api.SystemNTP{Servers: []string{"192.0.2.1"}}}}); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err := runImport(t, c)
		if err != nil || stdout != "" || strings.Contains(stderr, covers) || strings.Contains(stderr, wholeSet) != warns ||
			!strings.Contains(stderr, "  SwitchSystem mine (managementPolicy "+string(policy)+")\n    another value on the switch: ntp.servers\n") || strings.Contains(stderr, "192.0.2.") {
			t.Errorf("%s: %v\n%s\n%s", policy, err, stdout, stderr)
		}
	}
	vrf := succeeded(t, &switchcommand.ImportReport{Objects: []switchcommand.ImportObject{importObject("VRF", `{"name":"VrfBlue"}`)}})
	if _, stderr, err := runImport(t, importCluster(t, interceptor.Funcs{}, vrf, api.SwitchConfigCapabilityImport)); err != nil || strings.Contains(stderr, wholeSet) {
		t.Errorf("a VRF: %v\n%s", err, stderr)
	}
}
