// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	flowcontrolv1 "k8s.io/api/flowcontrol/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

var _ = Describe("Switch API access", Ordered, func() {
	const managerUser = "switch-access-test-manager"
	var (
		managerClient client.WithWatch
		recorder      *recordedEvents
		now           time.Time
		clock         = func() time.Time { return now }
		handler       http.Handler
		windows       *EnrollmentReconciler
		access        *SwitchAccessReconciler
		approver      *CSRApproverReconciler
	)

	repoPath := func(p ...string) string { return filepath.Join(append([]string{"..", ".."}, p...)...) }

	// bindManager binds a role from a manifest to the test manager user.
	bindManager := func(obj client.Object) {
		GinkgoHelper()
		switch o := obj.(type) {
		case *rbacv1.ClusterRole:
			o.Name = managerUser + "-" + o.Name
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}},
			})).To(Succeed())
		case *rbacv1.Role:
			o.Name = managerUser + "-" + o.Name
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}},
			})).To(Succeed())
		}
	}

	BeforeAll(func() {
		for _, ns := range []string{enrollment.DefaultNamespace, api.SwitchConfigNamespace} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))).To(Succeed())
		}

		// The manager runs with exactly the shipped RBAC: the generated
		// ClusterRole, the enrollment and compiler Roles, and
		// config/switch-access. Creating the per-switch Role and RoleBinding
		// with it proves the manager holds what it grants.
		generated := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "rbac", "role.yaml"), generated)
		bindManager(generated)
		for _, p := range [][]string{
			{"config", "enrollment", "role.yaml"},
			{"config", "switchconfig", "role.yaml"},
			{"config", "switch-access", "manager_role.yaml"},
		} {
			role := &rbacv1.Role{}
			loadManifest(repoPath(p...), role)
			bindManager(role)
		}
		approverRole := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "switch-access", "approver_role.yaml"), approverRole)
		bindManager(approverRole)

		// The switch group's renewal grant, the flow schema and the
		// priority level are applied as shipped.
		switchRole := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "switch-access", "switch_role.yaml"), switchRole)
		Expect(k8sClient.Create(ctx, switchRole)).To(Succeed())
		switchBinding := &rbacv1.ClusterRoleBinding{}
		loadManifest(repoPath("config", "switch-access", "switch_role_binding.yaml"), switchBinding)
		Expect(switchBinding.Subjects).To(ConsistOf(rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}))
		Expect(k8sClient.Create(ctx, switchBinding)).To(Succeed())
		pl := &flowcontrolv1.PriorityLevelConfiguration{}
		loadManifest(repoPath("config", "switch-access", "prioritylevel.yaml"), pl)
		Expect(k8sClient.Create(ctx, pl)).To(Succeed())
		fs := &flowcontrolv1.FlowSchema{}
		loadManifest(repoPath("config", "switch-access", "flowschema.yaml"), fs)
		Expect(k8sClient.Create(ctx, fs)).To(Succeed())

		user, err := testEnv.AddUser(envtest.User{Name: managerUser}, cfg)
		Expect(err).NotTo(HaveOccurred())
		managerClient, err = client.NewWithWatch(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		// The approver compares the request's creation time, set by
		// kube-apiserver, with the window, so the clock starts at real time.
		now = time.Now().Truncate(time.Second)
		recorder = &recordedEvents{}
		windows = &EnrollmentReconciler{Client: managerClient, APIReader: managerClient, Recorder: recorder, Now: clock}
		server := enrollment.NewServer(managerClient, managerClient, enrollment.Options{Recorder: recorder, Now: clock})
		mux := http.NewServeMux()
		ztp.RegisterGenerated(mux, managerClient, ztp.GeneratedOptions{Enrollment: &ztp.EnrollmentOptions{
			Issuer: server, APIServer: "https://api.fabric.example:6443", APIServerCABundle: cfg.CAData,
		}})
		server.Register(mux)
		handler = mux
		access = &SwitchAccessReconciler{Client: managerClient, APIReader: managerClient}
		approver = &CSRApproverReconciler{
			Client: managerClient, APIReader: managerClient, EnrollmentRequester: managerUser,
			Access: access, Recorder: recorder,
		}
	})

	reconcileAccess := func(name string) {
		GinkgoHelper()
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	reconcileCSR := func(name string) {
		GinkgoHelper()
		_, err := approver.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	getCSR := func(name string) *certificatesv1.CertificateSigningRequest {
		GinkgoHelper()
		csr := &certificatesv1.CertificateSigningRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, csr)).To(Succeed())
		return csr
	}
	csrGone := func(name string) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &certificatesv1.CertificateSigningRequest{}))
	}
	conditionTypes := func(csr *certificatesv1.CertificateSigningRequest) []certificatesv1.RequestConditionType {
		var out []certificatesv1.RequestConditionType
		for _, c := range csr.Status.Conditions {
			out = append(out, c.Type)
		}
		return out
	}
	binding := func(name string) (*rbacv1.RoleBinding, error) {
		rb := &rbacv1.RoleBinding{}
		return rb, k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, rb)
	}

	// newSwitch creates an enrolling Switch together with the objects the
	// compiler would write for it.
	newSwitch := func(name, addr string, approval api.EnrollmentApproval) *fakeSwitch {
		GinkgoHelper()
		sw := &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: api.SwitchSpec{
				MacAddress: "AA:BB:CC:00:01:" + addr[len(addr)-2:], SerialNumber: "SN-" + name,
				ZTP: &api.ZTP{SourceAddress: addr}, ProvisioningGeneration: 1,
			},
		}
		if approval != "" {
			sw.Spec.Enrollment = &api.SwitchEnrollment{Approval: approval}
		}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
			Spec:       api.SwitchConfigSpec{SchemaVersion: 1},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
			Data:       map[string][]byte{"bgp-password": []byte("secret-of-" + name)},
		})).To(Succeed())
		return &fakeSwitch{handler: handler, name: name, remote: addr, serial: "SN-" + name, mac: sw.Spec.MacAddress}
	}

	// enroll opens the window, redeems the join token and returns the
	// enrollment request's name.
	enroll := func(s *fakeSwitch) string {
		GinkgoHelper()
		_, err := windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: s.name}})
		Expect(err).NotTo(HaveOccurred())
		_, b := s.fetchBootstrap()
		rec := s.enroll(b, b.JoinToken, newSwitchKey())
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		return enrolledCSRName(rec)
	}

	// switchClient authenticates with a client certificate for a switch
	// identity. envtest has no signer, so the test environment issues it.
	switchClient := func(name string, gen int64) (client.WithWatch, *rest.Config) {
		GinkgoHelper()
		username := api.SwitchIdentityUsername(name, gen)
		user, err := testEnv.AddUser(envtest.User{Name: username, Groups: []string{api.SwitchIdentityGroup}}, cfg)
		Expect(err).NotTo(HaveOccurred())
		c, err := client.NewWithWatch(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return c, user.Config()
	}

	// createRenewal submits a CSR as a switch.
	createRenewal := func(c client.Client, name, cn string, orgs ...string) string {
		GinkgoHelper()
		key := newSwitchKey()
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn, Organization: orgs}}, key)
		Expect(err).NotTo(HaveOccurred())
		csr := &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
				SignerName:        certificatesv1.KubeAPIServerClientSignerName,
				ExpirationSeconds: ptr.To(int32(enrollment.CertificateLifetime.Seconds())),
				Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			},
		}
		Expect(c.Create(ctx, csr)).To(Succeed())
		return name
	}

	forbidden := func(err error) bool { return apierrors.IsForbidden(err) }

	It("grants an enrolled switch access to its own objects and denies it every other switch's", func() {
		a := newSwitch("access-a", "192.0.2.31", "")
		b := newSwitch("access-b", "192.0.2.32", "")

		// Not enrolled yet: no RBAC.
		reconcileAccess(a.name)
		_, err := binding(a.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		for _, s := range []*fakeSwitch{a, b} {
			name := enroll(s)
			reconcileCSR(name)
			Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
			Expect(getSwitch(s.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
			rb, err := binding(s.name)
			Expect(err).NotTo(HaveOccurred())
			Expect(rb.Subjects).To(ConsistOf(rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:" + s.name + ":1"}))
			Expect(recorder.has(s.name, "EnrollmentApproved")).To(BeTrue())
		}
		// Every rule is restricted to the switch's own objects.
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}, role)).To(Succeed())
		Expect(role.Rules).NotTo(BeEmpty())
		for _, r := range role.Rules {
			Expect(r.ResourceNames).To(Equal([]string{a.name}), "rule %v", r)
			Expect(r.Verbs).NotTo(ContainElements("create", "delete", "deletecollection", "*"))
		}
		// The manager created the Lease: the switch cannot.
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}, lease)).To(Succeed())

		ca, _ := switchClient(a.name, 1)
		ns := client.InNamespace(api.SwitchConfigNamespace)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}
		other := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: b.name}

		// Its own objects: read SwitchConfig, list and watch it by name,
		// report status, read its Secret, renew its Lease.
		sc := &api.SwitchConfig{}
		Expect(ca.Get(ctx, own, sc)).To(Succeed())
		list := &api.SwitchConfigList{}
		Expect(ca.List(ctx, list, ns, client.MatchingFields{"metadata.name": a.name})).To(Succeed())
		Expect(list.Items).To(HaveLen(1))
		w, err := ca.Watch(ctx, &api.SwitchConfigList{}, ns, client.MatchingFields{"metadata.name": a.name})
		Expect(err).NotTo(HaveOccurred())
		Eventually(w.ResultChan()).Should(Receive())
		w.Stop()
		patched := sc.DeepCopy()
		patched.Status.AppliedGeneration = sc.Generation
		Expect(ca.Status().Patch(ctx, patched, client.MergeFrom(sc))).To(Succeed())
		secret := &corev1.Secret{}
		Expect(ca.Get(ctx, own, secret)).To(Succeed())
		Expect(ca.List(ctx, &corev1.SecretList{}, ns, client.MatchingFields{"metadata.name": a.name})).To(Succeed())
		Expect(ca.Get(ctx, own, lease)).To(Succeed())
		lease.Spec.HolderIdentity = ptr.To("switch:access-a:1")
		Expect(ca.Update(ctx, lease)).To(Succeed())

		// Everything else is denied.
		Expect(ca.Get(ctx, other, &api.SwitchConfig{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, other, &corev1.Secret{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, other, &coordinationv1.Lease{})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &api.SwitchConfigList{}, ns)).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &api.SwitchConfigList{}, ns, client.MatchingFields{"metadata.name": b.name})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &corev1.SecretList{}, ns)).To(Satisfy(forbidden))
		_, err = ca.Watch(ctx, &api.SwitchConfigList{}, ns)
		Expect(err).To(Satisfy(forbidden))
		otherSC := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, other, otherSC)).To(Succeed())
		otherPatched := otherSC.DeepCopy()
		otherPatched.Status.AppliedGeneration = 99
		Expect(ca.Status().Patch(ctx, otherPatched, client.MergeFrom(otherSC))).To(Satisfy(forbidden))
		// Its own spec, its own Secret's content and its own Lease's
		// deletion are not the switch's to change.
		specPatched := sc.DeepCopy()
		specPatched.Spec.SchemaVersion = 2
		Expect(ca.Patch(ctx, specPatched, client.MergeFrom(sc))).To(Satisfy(forbidden))
		Expect(ca.Update(ctx, secret)).To(Satisfy(forbidden))
		Expect(ca.Delete(ctx, lease)).To(Satisfy(forbidden))
		Expect(ca.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: api.SwitchConfigNamespace}})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, client.ObjectKey{Name: a.name}, &api.Switch{})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &certificatesv1.CertificateSigningRequestList{})).To(Satisfy(forbidden))

		// The manager can write RBAC in sonic-switches only.
		err = managerClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "escape", Namespace: "default"}})
		Expect(err).To(Satisfy(forbidden))
		// And it cannot grant what it does not hold, even there.
		err = managerClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "escalate", Namespace: api.SwitchConfigNamespace},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"delete"}}},
		})
		Expect(err).To(Satisfy(forbidden))
	})

	It("approves a renewal of the switch's own identity and denies and deletes every other", func() {
		ca, _ := switchClient("access-a", 1)

		own := createRenewal(ca, "renew-access-a", "switch:access-a:1", api.SwitchIdentityGroup)
		reconcileCSR(own)
		Expect(conditionTypes(getCSR(own))).To(ConsistOf(certificatesv1.CertificateApproved))
		Expect(getCSR(own).Spec.Username).To(Equal("switch:access-a:1"))

		for _, tc := range []struct {
			name, cn string
			orgs     []string
		}{
			{"renew-forged-b", "switch:access-b:1", []string{api.SwitchIdentityGroup}},
			{"renew-extra-group", "switch:access-a:1", []string{"sonic-operator:admins", api.SwitchIdentityGroup}},
			{"renew-nodes-group", "switch:access-a:1", []string{"system:nodes"}},
			{"renew-next-gen", "switch:access-a:2", []string{api.SwitchIdentityGroup}},
		} {
			name := createRenewal(ca, tc.name, tc.cn, tc.orgs...)
			reconcileCSR(name)
			Expect(csrGone(name)).To(BeTrue(), "%s must be denied and deleted", tc.name)
		}
		Expect(recorder.has("access-a", "RenewalDenied")).To(BeTrue())

		// A request that only pretends to be an enrollment is a switch
		// request, and is denied.
		fake := createRenewal(ca, "fake-enrollment", "switch:access-b:1", api.SwitchIdentityGroup)
		csr := getCSR(fake)
		csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
		Expect(k8sClient.Update(ctx, csr)).To(Succeed())
		reconcileCSR(fake)
		Expect(csrGone(fake)).To(BeTrue())

		// Without its RoleBinding the identity cannot renew, even at the
		// current generation. The controller restores the binding while the
		// switch stays enrolled.
		rb, err := binding("access-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, rb)).To(Succeed())
		unbound := createRenewal(ca, "renew-unbound-a", "switch:access-a:1", api.SwitchIdentityGroup)
		reconcileCSR(unbound)
		Expect(csrGone(unbound)).To(BeTrue())
		reconcileAccess("access-a")
		_, err = binding("access-a")
		Expect(err).NotTo(HaveOccurred())

		// Requests from anyone else are left alone.
		admin := createRenewal(k8sClient, "not-a-switch", "alice")
		reconcileCSR(admin)
		Expect(getCSR(admin).Status.Conditions).To(BeEmpty())
	})

	It("cuts the old identity off at once when the provisioning generation is bumped, and never lets it back", func() {
		ca, _ := switchClient("access-a", 1)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "access-a"}
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		oldEnrollment := getSwitch("access-a").Status.Enrollment.CertificateSigningRequest

		sw := getSwitch("access-a")
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		reconcileAccess("access-a")
		_, err := binding("access-a")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		// No waiting: the very next request is denied.
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, own, &corev1.Secret{})).To(Satisfy(forbidden))
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, own, lease)).To(Succeed())
		Expect(ca.Update(ctx, lease)).To(Satisfy(forbidden))

		// A revoked identity keeps create on CSRs, but its renewal is
		// denied and deleted.
		renewal := createRenewal(ca, "renew-revoked-a", "switch:access-a:1", api.SwitchIdentityGroup)
		reconcileCSR(renewal)
		Expect(csrGone(renewal)).To(BeTrue())
		// The old approved enrollment request grants nothing again.
		reconcileCSR(oldEnrollment)
		_, err = binding("access-a")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// The new generation enrolls; only the new identity has access.
		now = now.Add(time.Minute)
		name := enroll(&fakeSwitch{handler: handler, name: "access-a", remote: "192.0.2.31", serial: "SN-access-a", mac: "AA:BB:CC:00:01:31"})
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
		rb, err := binding("access-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", "switch:access-a:2")))
		c2, _ := switchClient("access-a", 2)
		Expect(c2.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
		reconcileAccess("access-a")
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
	})

	It("waits for an operator with manual approval, and grants access once the operator approved", func() {
		m := newSwitch("access-manual", "192.0.2.33", api.EnrollmentApprovalManual)
		name := enroll(m)
		reconcileCSR(name)
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())
		Expect(getSwitch(m.name).Status.EnrolledProvisioningGeneration).To(BeZero())
		_, err := binding(m.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(recorder.has(m.name, "EnrollmentAwaitsApproval")).To(BeTrue())

		csr := getCSR(name)
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "Operator", LastUpdateTime: metav1.Now(),
		}}
		Expect(k8sClient.SubResource("approval").Update(ctx, csr)).To(Succeed())
		reconcileCSR(name)
		Expect(getSwitch(m.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		_, err = binding(m.name)
		Expect(err).NotTo(HaveOccurred())
	})

	It("denies an enrollment request that is not the one the join token was redeemed for, and does not approve after the window", func() {
		// The provisioning server's identity creates a request that the
		// token was not redeemed for.
		forged := createRenewal(managerClient, "forged-enrollment", "switch:access-b:1", api.SwitchIdentityGroup)
		csr := getCSR(forged)
		Expect(csr.Spec.Username).To(Equal(managerUser))
		csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
		csr.Annotations = map[string]string{enrollment.CSRAnnotationSwitch: "access-b"}
		Expect(k8sClient.Update(ctx, csr)).To(Succeed())
		reconcileCSR(forged)
		Expect(conditionTypes(getCSR(forged))).To(ConsistOf(certificatesv1.CertificateDenied))
		Expect(recorder.has("access-b", "EnrollmentDenied")).To(BeTrue())

		// A valid request that is processed only after its window was
		// replaced is denied too.
		late := newSwitch("access-late", "192.0.2.34", "")
		name := enroll(late)
		sw := getSwitch(late.name)
		sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "again"}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		now = now.Add(time.Minute)
		_, err := windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: late.name}})
		Expect(err).NotTo(HaveOccurred())
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateDenied))
		_, err = binding(late.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("removes access when the Switch is deleted", func() {
		cb, _ := switchClient("access-b", 1)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "access-b"}
		Expect(cb.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		Expect(k8sClient.Delete(ctx, getSwitch("access-b"))).To(Succeed())
		// envtest runs no garbage collector; the controller deletes the
		// RoleBinding itself.
		reconcileAccess("access-b")
		_, err := binding("access-b")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, own, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		Expect(cb.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
	})

	It("refuses to take over RBAC objects it did not create", func() {
		sw := getSwitch("access-manual")
		rb, err := binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
		rb.Labels = nil
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sw.Name}})
		Expect(err).To(MatchError(ContainSubstring("not controlled by Switch")))
		// Revocation leaves a foreign binding alone too.
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		reconcileAccess(sw.Name)
		_, err = binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
	})

	It("does not approve, and leaves no access, when the generation is bumped while the approver grants", func() {
		r := newSwitch("access-race", "192.0.2.35", "")
		name := enroll(r)

		// The approver has recorded the enrolled generation and is about to
		// write the Role and RoleBinding when an operator bumps the
		// generation. The switch access controller reconciles that before
		// either exists and so has nothing to revoke.
		bumped := false
		racing := &SwitchAccessReconciler{
			APIReader: managerClient,
			Client: interceptor.NewClient(managerClient, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*rbacv1.Role); ok && !bumped {
						bumped = true
						sw := getSwitch(r.name)
						Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
						sw.Spec.ProvisioningGeneration = 2
						Expect(k8sClient.Update(ctx, sw)).To(Succeed())
						reconcileAccess(r.name)
					}
					return c.Create(ctx, obj, opts...)
				},
			}),
		}
		racingApprover := *approver
		racingApprover.Access = racing
		_, err := racingApprover.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(MatchError(ContainSubstring("changed while access for switch:access-race:1 was granted")))
		Expect(bumped).To(BeTrue())

		// The binding the approver wrote for the old generation is gone, and
		// the request was not approved.
		_, err = binding(r.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: r.name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())
		c1, _ := switchClient(r.name, 1)
		Expect(c1.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: r.name}, &api.SwitchConfig{})).To(Satisfy(forbidden))

		// Checked again, the request is for an earlier generation and is denied.
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateDenied))
		_, err = binding(r.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("removes the Role and replaces the Lease left over from an earlier Switch of the same name", func() {
		const name = "access-race"
		earlier := metav1.OwnerReference{
			APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
			UID: types.UID("00000000-0000-0000-0000-00000000dead"), Controller: ptr.To(true),
		}
		meta := func() metav1.ObjectMeta {
			return metav1.ObjectMeta{
				Name: name, Namespace: api.SwitchConfigNamespace,
				Labels: map[string]string{
					switchAccessLabelSwitch: name, switchAccessLabelComponent: switchAccessComponent, labelManagedBy: managedBySonicOperator,
				},
				OwnerReferences: []metav1.OwnerReference{earlier},
			}
		}
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: meta(), Rules: switchRules(name)})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: meta(),
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:" + name + ":1"}},
		})).To(Succeed())

		// The Switch is not enrolled: both go, and the controller comes back
		// to check again.
		res, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(switchAccessResync))
		_, err = binding(name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))

		// A Lease of the earlier Switch, which garbage collection would
		// delete, is replaced by one the current Switch controls.
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		lease.OwnerReferences = []metav1.OwnerReference{earlier}
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		now = now.Add(time.Minute)
		csr := enroll(&fakeSwitch{handler: handler, name: name, remote: "192.0.2.35", serial: "SN-" + name, mac: "AA:BB:CC:00:01:35"})
		reconcileCSR(csr)
		Expect(conditionTypes(getCSR(csr))).To(ConsistOf(certificatesv1.CertificateApproved))
		sw := getSwitch(name)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		Expect(metav1.GetControllerOf(lease)).To(HaveField("UID", sw.UID))
		c2, _ := switchClient(name, 2)
		Expect(c2.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		Expect(c2.Update(ctx, lease)).To(Succeed())
	})

	It("classifies switch requests into the switch flow schema", func() {
		fs := &flowcontrolv1.FlowSchema{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "sonic-operator-switches"}, fs)).To(Succeed())
		for _, c := range []struct {
			name string
			gen  int64
		}{{"access-a", 2}, {"access-a", 1}} { // enrolled and revoked
			_, rc := switchClient(c.name, c.gen)
			httpClient, err := rest.HTTPClientFor(rc)
			Expect(err).NotTo(HaveOccurred())
			url := fmt.Sprintf("%s/apis/%s/namespaces/%s/switchconfigs/%s", strings.TrimSuffix(rc.Host, "/"), api.GroupVersion.String(), api.SwitchConfigNamespace, c.name)
			Eventually(func(g Gomega) {
				resp, err := httpClient.Get(url)
				g.Expect(err).NotTo(HaveOccurred())
				_ = resp.Body.Close()
				g.Expect(resp.Header.Get("X-Kubernetes-PF-FlowSchema-UID")).To(Equal(string(fs.UID)))
			}).Should(Succeed())
		}
	})
})
