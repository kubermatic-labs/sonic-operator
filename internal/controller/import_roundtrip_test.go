// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/kubectlsonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic/importtest"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

// The round trip of kubectl sonic import: the running configuration, through
// the real command, API server, compiler and translation, gives requests that
// write nothing to that configuration.
var _ = Describe("kubectl sonic import", Ordered, func() {
	const secretNamespace = "default"

	BeforeEach(func() { ensureSwitchConfigNamespace() })

	setup := func(name string, db map[string]map[string]string) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		r := &SwitchReconciler{Client: k8sClient, APIReader: k8sClient}
		for key := range db {
			if port, ok := strings.CutPrefix(key, "PORT|"); ok {
				Expect(r.EnsureInterface(ctx, ctrl.Log, sw, swtypes.Interface{Name: "eth" + strings.TrimPrefix(port, "Ethernet"), NativeName: port})).To(Succeed())
			}
		}
		sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}, Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
		_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc); err != nil {
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		}
		sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic-community", Capabilities: []string{api.SwitchConfigCapabilityImport}}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	}

	// run runs the command, with a switch that answers from db.
	run := func(name string, db map[string]map[string]string, args ...string) (stdout, stderr string) {
		GinkgoHelper()
		done := make(chan struct{})
		answered := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(answered)
			for {
				select {
				case <-done:
					return
				case <-time.After(20 * time.Millisecond):
				}
				cmd := &api.SwitchCommand{}
				if k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, cmd) != nil || cmd.Spec.Request == nil || cmd.Status.RequestID == cmd.Spec.Request.ID {
					continue
				}
				Expect(cmd.Spec.Request.Command).To(Equal(api.SwitchCommandImport))
				report, err := sonic.ImportSnapshot(ctx, db, sonic.ImportHost{})
				Expect(err).NotTo(HaveOccurred())
				out, err := switchcommand.EncodeImport(report, switchlet.DefaultCommandOutput)
				Expect(err).NotTo(HaveOccurred())
				now := metav1.Now()
				cmd.Status = api.SwitchCommandStatus{RequestID: cmd.Spec.Request.ID, Command: cmd.Spec.Request.Command, Phase: api.SwitchCommandSucceeded, StartTime: &now, CompletionTime: &now, Output: string(out), OutputBytes: int64(len(out))}
				Expect(k8sClient.Status().Update(ctx, cmd)).To(Succeed())
			}
		}()
		var out, errOut bytes.Buffer
		terminal := false
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: k8sClient, Out: &out, Terminal: &terminal, PollInterval: 20 * time.Millisecond})
		cmd.SetErr(&errOut)
		cmd.SetArgs(append([]string{"import", name, "--secret-namespace", secretNamespace}, args...))
		err := cmd.ExecuteContext(ctx)
		close(done)
		<-answered
		Expect(err).NotTo(HaveOccurred(), errOut.String())
		return out.String(), errOut.String()
	}

	decode := func(text string) []*unstructured.Unstructured {
		GinkgoHelper()
		var out []*unstructured.Unstructured
		d := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(text), 4096)
		for {
			u := &unstructured.Unstructured{}
			err := d.Decode(&u.Object)
			if errors.Is(err, io.EOF) {
				return out
			}
			Expect(err).NotTo(HaveOccurred())
			out = append(out, u)
		}
	}

	// apply does what kubectl apply does with an object it has not seen.
	apply := func(u *unstructured.Unstructured) {
		GinkgoHelper()
		existing := u.DeepCopy()
		if k8sClient.Get(ctx, client.ObjectKeyFromObject(u), existing) == nil {
			Expect(u.GetKind()).To(Equal("SwitchInterface"), "only a SwitchInterface may exist")
			patch, err := json.Marshal(u.Object)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Patch(ctx, existing, client.RawPatch(types.MergePatchType, patch))).To(Succeed())
			return
		}
		Expect(k8sClient.Create(ctx, u.DeepCopy())).To(Succeed(), u.GetKind()+" "+u.GetName())
	}

	secretsOf := func(name string) *switchlet.SecretValues {
		secret := &corev1.Secret{}
		if k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, secret) != nil {
			return nil
		}
		return &switchlet.SecretValues{Values: secret.Data, Version: secret.ResourceVersion}
	}

	// releaseMLAG gives the peer the mirrored SwitchMLAG and lets the two
	// switchlets report until the manager releases MLAG to name.
	releaseMLAG := func(r *SwitchConfigReconciler, objects []*unstructured.Unstructured, name, peer string) {
		GinkgoHelper()
		own := &api.SwitchMLAG{}
		for _, u := range objects {
			if u.GetKind() == "SwitchMLAG" {
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: u.GetName()}, own)).To(Succeed())
			}
		}
		mirror := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: peer}, Spec: *own.Spec.DeepCopy()}
		mirror.Spec.SwitchRef.Name, mirror.Spec.PeerSwitchRef.Name = peer, name
		mirror.Spec.LocalAddress, mirror.Spec.PeerAddress = own.Spec.PeerAddress, own.Spec.LocalAddress
		Expect(k8sClient.Create(ctx, mirror)).To(Succeed())
		for range 6 {
			for _, sw := range []string{name, peer} {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
				Expect(err).NotTo(HaveOccurred())
				sc := &api.SwitchConfig{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
				if sw == name && sc.Spec.MLAG != nil && sc.Spec.MLAG.Mode == api.SwitchConfigMLAGApply {
					return
				}
				sc.Status.AppliedGeneration = sc.Generation
				sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic-community", Capabilities: []string{api.SwitchConfigCapabilityMLAG, api.SwitchConfigCapabilityImport}}
				if sc.Spec.MLAG != nil {
					sc.Status.MLAG = &api.SwitchConfigMLAGStatus{CheckID: sc.Spec.MLAG.CheckID, Eligible: true, Reason: api.SwitchConfigMLAGReasonEligible, CheckedAt: metav1.Now()}
				}
				Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
				obj := &api.Switch{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, obj)).To(Succeed())
				meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionTrue, Reason: "Test"})
				Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
			}
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(own), own)).To(Succeed())
		Fail(fmt.Sprintf("MLAG is not released: %+v", own.Status.Conditions))
	}

	kinds := map[string]bool{}
	for _, fixture := range importtest.Fixtures {
		It("changes nothing on the "+fixture+" example once its objects are set to Manage", func() {
			name, db := "import-"+fixture, importtest.Load(fixture)
			setup(name, db)
			var args []string
			if fixture == "mlag" {
				peer := name + "-peer"
				Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: peer}})).To(Succeed())
				args = []string{"--mlag-peer", peer}
			}
			stdout, stderr := run(name, db, args...)
			again, _ := run(name, db, args...)
			Expect(again).To(Equal(stdout), "the output is deterministic")
			Expect(stdout).NotTo(ContainSubstring("example-community-1"))
			Expect(stderr).NotTo(ContainSubstring("example-community-1"))
			Expect(stdout).NotTo(ContainSubstring("manage-admin-state"))

			objects := decode(stdout)
			report, err := sonic.ImportSnapshot(ctx, db, sonic.ImportHost{})
			Expect(err).NotTo(HaveOccurred())
			Expect(objects).To(HaveLen(len(report.Objects)), stderr)
			names := map[string]bool{}
			for _, u := range objects {
				id := u.GetKind() + "/" + u.GetName()
				Expect(names).NotTo(HaveKey(id))
				names[id] = true
				policy, _, _ := unstructured.NestedString(u.Object, "spec", "managementPolicy")
				Expect(policy).To(Equal("Observe"), id)
				Expect(u.GetAnnotations()).To(BeEmpty(), id)
				apply(u)
			}
			if strings.Contains(stderr, "create secret") {
				var community string
				for key := range db {
					if c, ok := strings.CutPrefix(key, "SNMP_COMMUNITY|"); ok {
						community = c
					}
				}
				Expect(stderr).To(ContainSubstring("kubectl -n " + secretNamespace + " create secret generic " + name + "-snmp --from-file=community="))
				Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: secretNamespace, Name: name + "-snmp"}, Data: map[string][]byte{"community": []byte(community)}})).To(Succeed())
			}

			r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
			compile := func() *swtypes.SwitchConfigDelivery {
				GinkgoHelper()
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
				Expect(err).NotTo(HaveOccurred())
				sc := &api.SwitchConfig{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
				d, err := switchlet.Translate(sc, 0, secretsOf(name))
				Expect(err).NotTo(HaveOccurred())
				return d
			}
			By("configuring nothing while the objects observe")
			Expect(compile().Entries).To(BeEmpty())

			By("setting every object to Manage")
			for _, u := range objects {
				u := u.DeepCopy()
				Expect(k8sClient.Patch(ctx, u, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"managementPolicy":"Manage"}}`)))).To(Succeed())
			}
			if fixture == "mlag" {
				releaseMLAG(r, objects, name, name+"-peer")
			}
			d := compile()
			for _, u := range objects {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(u), u)).To(Succeed())
				raw, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
				var conditions []metav1.Condition
				text, err := json.Marshal(raw)
				Expect(err).NotTo(HaveOccurred())
				Expect(json.Unmarshal(text, &conditions)).To(Succeed())
				c := meta.FindStatusCondition(conditions, ConditionCompiled)
				Expect(c).NotTo(BeNil(), u.GetKind()+" "+u.GetName())
				Expect(c.Status).To(Equal(metav1.ConditionTrue), u.GetKind()+" "+u.GetName()+": "+c.Message)
			}
			sent := map[string]int{}
			for _, e := range d.Entries {
				kinds[e.Network.Kind] = true
				sent[e.Network.Kind]++
				// Compared here, field by field, and not with the import's
				// own check.
				rows, err := sonic.RequestRows(db, e.Network)
				Expect(err).NotTo(HaveOccurred(), e.Source)
				Expect(rows).NotTo(BeEmpty(), e.Source)
				tables := map[string]bool{}
				for key, fields := range rows {
					table, _, _ := strings.Cut(key, "|")
					tables[table] = true
					for field, value := range fields {
						Expect(db[key]).To(HaveKeyWithValue(field, value), e.Source+": "+key)
					}
				}
				if swtypes.HostKind(e.Network.Kind) {
					// These kinds replace whole tables.
					for key, fields := range db {
						if table, _, _ := strings.Cut(key, "|"); tables[table] {
							Expect(rows).To(HaveKeyWithValue(key, fields), e.Source)
						}
					}
				}
			}
			want := map[string]int{}
			for _, o := range report.Objects {
				want[o.Kind]++
			}
			Expect(sent).To(Equal(want), "every object reaches the switch")

			By("naming what exists instead of printing it again")
			stdout, stderr = run(name, db, args...)
			Expect(stdout).To(BeEmpty())
			for _, u := range objects {
				Expect(stderr).To(ContainSubstring(u.GetKind()+" "+u.GetName()+" (managementPolicy Manage)\n    no difference\n"), stderr)
			}
		})
	}

	It("covered every kind with these examples", func() {
		Expect(slices.Sorted(maps.Keys(kinds))).To(Equal(slices.Sorted(slices.Values(sonic.ImportedKinds()))))
	})
})
