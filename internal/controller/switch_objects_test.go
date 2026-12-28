// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Names of a switch's own objects", func() {
	const ns = api.SwitchConfigNamespace
	BeforeEach(ensureSwitchConfigNamespace)

	compiler := func(c client.Client) *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: c, APIReader: c}
	}
	request := func(name string) ctrl.Request {
		return ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}
	}
	compile := func(name string) {
		GinkgoHelper()
		_, err := compiler(k8sClient).Reconcile(ctx, request(name))
		Expect(err).NotTo(HaveOccurred())
	}
	windows := func(name string) (ctrl.Result, error) {
		return (&EnrollmentReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: &recordedEvents{}, Now: time.Now}).Reconcile(ctx, request(name))
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	get := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, sc)).To(Succeed())
		return sc
	}
	perSwitch := func() []client.Object {
		return []client.Object{&api.SwitchConfig{}, &corev1.Secret{}, &api.SwitchCommand{}, &coordinationv1.Lease{}}
	}
	expectGone := func(name string) {
		GinkgoHelper()
		for _, o := range perSwitch() {
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, o)).To(Satisfy(apierrors.IsNotFound), "%T %s", o, name)
		}
	}
	addVRF := func(sw, vrf string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + vrf}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "Vrf" + vrf}})).To(Succeed())
	}
	bump := func(name string, gen int64) {
		GinkgoHelper()
		sw := getSwitch(name)
		sw.Spec.ProvisioningGeneration = gen
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
	}
	// beta1Switch creates a switch as v0.2.0-beta.1 leaves it: enrolled at
	// generation 1, with a SwitchConfig its switchlet applied, a Secret, a
	// Lease and a SwitchCommand of the switch's name, and no record of a name.
	beta1Switch := func(name, mac string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{MacAddress: mac, SerialNumber: "SN-" + name, ProvisioningGeneration: 1}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		sw.Status.EnrolledProvisioningGeneration = 1
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-snmp", Namespace: "default"},
			Data: map[string][]byte{"community": []byte("marker-1")}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			SNMP:                &api.SystemSNMP{Location: "rack 1", CommunitySecretRef: &api.HostSecretKeyReference{Namespace: "default", Name: name + "-snmp", Key: "community"}},
		}})).To(Succeed())
		addVRF(name, "a")
		compile(name)
		sc := get(name)
		sc.Labels = nil
		Expect(k8sClient.Update(ctx, sc)).To(Succeed())
		sc.Status.AppliedGeneration, sc.Status.AttemptedGeneration = sc.Generation, sc.Generation
		sc.Status.SupportedSchemaVersions = []int32{1}
		sc.Status.Driver = &api.SwitchConfigDriverStatus{Name: "sonic", Version: "v0.2.0-beta.1", Capabilities: []string{api.SwitchConfigCapabilitySwitchletUpgrade}}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		owner := []metav1.OwnerReference{switchOwnerReference(sw)}
		Expect(k8sClient.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, OwnerReferences: owner}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, OwnerReferences: owner}})).To(Succeed())
		return getSwitch(name)
	}

	It("keeps the objects of a switch that v0.2.0-beta.1 enrolled as they are until its generation is bumped", func() {
		const name = "objname-beta1"
		beta1Switch(name, "AA:BB:CC:00:0E:01")
		before := get(name)
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(before), secret)).To(Succeed())

		// The compiler may run before the enrollment controller and after it.
		compile(name)
		_, err := windows(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(getSwitch(name).Status.SwitchObjects).To(Equal(&api.SwitchObjectsStatus{ProvisioningGeneration: 1, Name: name}))
		compile(name)
		Expect(get(name)).To(Equal(before), "nothing is written to the SwitchConfig")
		after := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(before), after)).To(Succeed())
		Expect(after).To(Equal(secret))
		expectGone(name + "-g1")

		// A reopened window is the same generation.
		sw := getSwitch(name)
		sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "again"}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		_, err = windows(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(getSwitch(name).ObjectName()).To(Equal(name))

		// A change is the next generation of the same SwitchConfig.
		addVRF(name, "b")
		compile(name)
		changed := get(name)
		Expect(changed.UID).To(Equal(before.UID))
		Expect(changed.Generation).To(Equal(before.Generation + 1))
	})

	It("creates the SwitchConfig of a new generation with the pause of its switch", func() {
		const name = "objname-pause-mark"
		beta1Switch(name, "AA:BB:CC:00:0E:21")
		_, err := windows(name)
		Expect(err).NotTo(HaveOccurred())
		before := get(name)
		bump(name, 2)
		_, err = windows(name)
		Expect(err).NotTo(HaveOccurred())
		cached := getSwitch(name)
		addVRF(name, "b")
		setPaused(name, true)

		// The cache does not show the pause yet, and the pass ends with the Create.
		var created *api.SwitchConfig
		stale := interceptor.NewClient(watchClient(), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if sw, ok := obj.(*api.Switch); ok && key.Name == name {
					cached.DeepCopyInto(sw)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				if sc, ok := obj.(*api.SwitchConfig); ok {
					created = sc.DeepCopy()
					return errors.New("the manager stops here")
				}
				return nil
			},
		})
		_, err = (&SwitchConfigReconciler{Client: stale, APIReader: k8sClient}).Reconcile(ctx, request(name))
		Expect(err).To(MatchError(ContainSubstring("the manager stops here")))
		Expect(created).NotTo(BeNil())
		Expect(created.Name).To(Equal(name + "-g2"))
		Expect(api.SwitchConfigPaused(created)).To(BeTrue(), "a switchlet could start the generation of a paused switch")
		Expect(created.Annotations).To(HaveKeyWithValue(api.SwitchConfigAnnotationPauseReason, "CHG-7"))

		compile(name)
		after := get(name + "-g2")
		Expect(after.UID).To(Equal(created.UID))
		Expect(after.Generation).To(Equal(int64(1)))
		Expect(after.Spec).To(Equal(before.Spec), "the change is held")
		Expect(api.SwitchConfigPaused(after)).To(BeTrue())
		expectGone(name)

		setPaused(name, false)
		compile(name)
		after = get(name + "-g2")
		Expect(api.SwitchConfigPaused(after)).To(BeFalse())
		Expect(after.Generation).To(Equal(int64(2)))
		Expect(after.Spec.VRFs).To(HaveLen(2))
	})

	It("moves the configuration, the Secret and what the switch reported to the objects of a new generation", func() {
		const name = "objname-bump"
		beta1Switch(name, "AA:BB:CC:00:0E:02")
		_, err := windows(name)
		Expect(err).NotTo(HaveOccurred())
		// A changed value counts up spec.secretRevision, which must not go back.
		source := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: name + "-snmp"}, source)).To(Succeed())
		source.Data["community"] = []byte("marker-2")
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		compile(name)
		before := get(name)
		Expect(before.Spec.SecretRevision).NotTo(BeZero())

		bump(name, 2)
		_, err = windows(name)
		Expect(err).NotTo(HaveOccurred())
		sw := getSwitch(name)
		Expect(sw.Status.SwitchObjects).To(Equal(&api.SwitchObjectsStatus{ProvisioningGeneration: 2, Name: name + "-g2"}))
		Expect(meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionProvisioningWindowOpen)).To(BeTrue())
		compile(name)

		after := get(name + "-g2")
		Expect(after.Spec).To(Equal(before.Spec))
		Expect(after.Generation).To(Equal(int64(1)))
		Expect(after.Labels).To(HaveKeyWithValue(api.SwitchLabel, name))
		Expect(metav1.GetControllerOf(after)).To(HaveField("UID", sw.UID))
		Expect(reportedDriver(after)).To(Equal(switchDriverRecord{SupportedSchemaVersions: []int32{1}, Capabilities: []string{api.SwitchConfigCapabilitySwitchletUpgrade}}))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(after), secret)).To(Succeed())
		Expect(secret.Data).To(HaveKeyWithValue("snmp-community", []byte("marker-2")))
		expectGone(name)

		By("compiling again without another write")
		compile(name)
		Expect(get(name + "-g2").ResourceVersion).To(Equal(after.ResourceVersion))

		By("bumping again before the switch enrolled")
		bump(name, 3)
		compile(name)
		Expect(get(name + "-g3").Spec).To(Equal(before.Spec))
		Expect(reportedDriver(get(name + "-g3")).Capabilities).To(ConsistOf(api.SwitchConfigCapabilitySwitchletUpgrade))
		expectGone(name + "-g2")
	})

	It("keeps a change held that a pause holds when the generation is bumped", func() {
		const name = "objname-paused"
		beta1Switch(name, "AA:BB:CC:00:0E:03")
		before := get(name)
		setPaused(name, true)
		addVRF(name, "held")
		compile(name)
		bump(name, 2)
		compile(name)
		compile(name)
		Expect(get(name + "-g2").Spec).To(Equal(before.Spec))
		expectGone(name)
		setPaused(name, false)
		compile(name)
		Expect(get(name + "-g2").Spec.VRFs).To(ContainElement(HaveField("Name", "Vrfheld")))
	})

	It("finishes an interrupted move, and never leaves the switch without a SwitchConfig", func() {
		const name = "objname-interrupted"
		beta1Switch(name, "AA:BB:CC:00:0E:04")
		before := get(name)
		bump(name, 2)
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		By("stopping before the new SwitchConfig is created")
		c := interceptor.NewClient(base, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*api.SwitchConfig); ok {
				return errors.New("stopped")
			}
			return c.Create(ctx, obj, opts...)
		}})
		_, err = compiler(c).Reconcile(ctx, request(name))
		Expect(err).To(MatchError(ContainSubstring("stopped")))
		Expect(get(name)).To(Equal(before))
		for _, o := range perSwitch() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(before), o)).To(Succeed(), "%T", o)
		}

		By("stopping before the old objects are deleted")
		c = interceptor.NewClient(base, interceptor.Funcs{Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("stopped")
		}})
		addVRF(name, "later")
		_, err = compiler(c).Reconcile(ctx, request(name))
		Expect(err).To(MatchError(ContainSubstring("stopped")))
		Expect(get(name+"-g2").Spec.VRFs).To(HaveLen(2), "the new objects are not held up")
		Expect(get(name)).To(Equal(before), "nothing of the new generation is written to the old SwitchConfig")

		By("going on")
		compile(name)
		Expect(get(name + "-g2").Spec.VRFs).To(HaveLen(2))
		expectGone(name)
	})

	It("deletes only objects the Switch controls", func() {
		const name = "objname-foreign"
		beta1Switch(name, "AA:BB:CC:00:0E:05")
		foreign := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, foreign)).To(Succeed())
		foreign.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, foreign)).To(Succeed())
		// A SwitchConfig of an earlier Switch of the same name.
		earlier := get(name).DeepCopy()
		earlier.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: name + "-g7", OwnerReferences: earlier.OwnerReferences}
		earlier.OwnerReferences[0].UID = types.UID("00000000-0000-0000-0000-00000000dead")
		Expect(k8sClient.Create(ctx, earlier)).To(Succeed())
		bump(name, 2)
		compile(name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
		Expect(get(name + "-g7").UID).To(Equal(earlier.UID))
		Expect(get(name + "-g2").Spec.VRFs).To(HaveLen(1))
	})

	It("gives no switch the name of another switch's objects", func() {
		const name, other = "objname-clash", "objname-clash-g2"
		beta1Switch(other, "AA:BB:CC:00:0E:06")
		beta1Switch(name, "AA:BB:CC:00:0E:07")
		before, theirs := get(name), get(other)

		bump(name, 2)
		res, err := windows(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		sw := getSwitch(name)
		Expect(sw.Status.SwitchObjects).To(BeNil())
		window := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionProvisioningWindowOpen)
		Expect(window).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", windowReasonNameConflict), HaveField("Message", ContainSubstring("Set spec.provisioningGeneration"))))
		compile(name)
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, ConditionCompiled)).To(HaveField("Reason", compiledReasonObjectNameConflict))
		Expect(get(name)).To(Equal(before))
		Expect(get(other)).To(Equal(theirs))
		// Not even if the enrollment got that far.
		sw = getSwitch(name)
		sw.Status.EnrolledProvisioningGeneration = 2
		sw.Status.SwitchObjects = &api.SwitchObjectsStatus{ProvisioningGeneration: 2, Name: other}
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		Expect((&SwitchAccessReconciler{Client: k8sClient, APIReader: k8sClient}).Grant(ctx, sw)).To(MatchError(ContainSubstring("is not granted")))

		By("following the message")
		bump(name, 3)
		_, err = windows(name)
		Expect(err).NotTo(HaveOccurred())
		compile(name)
		Expect(get(name + "-g3").Spec).To(Equal(before.Spec))
		Expect(get(other)).To(Equal(theirs))
		expectGone(name)
	})
})
