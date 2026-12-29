// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
		if len(res.Objects) != 0 || len(res.Existing) != 1 || !strings.Contains(res.Existing[0], " mine ") {
			t.Errorf("%s: %q, existing %q", name, importNamesOf(res), res.Existing)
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
