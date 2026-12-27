// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

func allowReview(o runtime.Object) {
	o.(*authorizationv1.SelfSubjectAccessReview).Status.Allowed = true
}

// signer issues certificates for approved requests, like the csrsigning
// controller of kube-controller-manager, which envtest does not run.
type signer struct {
	key   *ecdsa.PrivateKey
	cert  *x509.Certificate
	caPEM string
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-signer"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(1000 * 24 * time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &signer{key: key, cert: cert, caPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// sign returns a certificate for the request, valid for at most limit and
// backdated by 5 minutes as Kubernetes does.
func (s *signer) sign(csr *certificatesv1.CertificateSigningRequest, limit time.Duration) ([]byte, error) {
	block, _ := pem.Decode(csr.Spec.Request)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	notBefore := time.Now().Add(-5 * time.Minute)
	lifetime := min(limit, time.Duration(*csr.Spec.ExpirationSeconds)*time.Second)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: req.Subject, NotBefore: notBefore, NotAfter: notBefore.Add(lifetime),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, s.cert, req.PublicKey, s.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

type preflightEnv struct {
	t     *testing.T
	env   *envtest.Environment
	admin client.Client
	kube  kubernetes.Interface
	// kubeconfig is a cluster administrator's.
	kubeconfig string
	// limit is the signer's longest lifetime; 0 stops the signer.
	limit atomic.Int64
	// seen is the last test request the signer saw, as it was created or
	// signed; key material in the plugin's output is searched with it.
	seen atomic.Pointer[certificatesv1.CertificateSigningRequest]
}

func newPreflightEnv(t *testing.T) *preflightEnv {
	t.Helper()
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		dirs, _ := filepath.Glob(filepath.Join("..", "..", "bin", "k8s", "*"))
		if len(dirs) == 0 {
			t.Skip("envtest binaries not found; run make setup-envtest or make test")
		}
		assets = dirs[0]
	}
	e := &preflightEnv{t: t, env: &envtest.Environment{BinaryAssetsDirectory: assets, ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}}}
	cfg, err := e.env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	if e.admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		t.Fatal(err)
	}
	if e.kube, err = kubernetes.NewForConfig(cfg); err != nil {
		t.Fatal(err)
	}
	e.kubeconfig = e.userKubeconfig("preflight-admin", "system:masters")
	return e
}

func (e *preflightEnv) userKubeconfig(name string, groups ...string) string {
	e.t.Helper()
	user, err := e.env.AddUser(envtest.User{Name: name, Groups: groups}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	data, err := user.KubeConfig()
	if err != nil {
		e.t.Fatal(err)
	}
	file := filepath.Join(e.t.TempDir(), "kubeconfig")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return file
}

// watchRequests runs the signer and, on every request it sees, the
// operator's CSR approver, which must not touch preflight's request.
func (e *preflightEnv) watchRequests(ctx context.Context, s *signer) {
	approver := &controller.CSRApproverReconciler{Client: e.admin, APIReader: e.admin, EnrollmentRequester: "preflight-admin"}
	csrs := e.kube.CertificatesV1().CertificateSigningRequests()
	for ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
		l, err := csrs.List(ctx, metav1.ListOptions{})
		if err != nil {
			continue
		}
		for i := range l.Items {
			csr := &l.Items[i]
			e.seen.Store(csr)
			if _, err := approver.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: csr.Name}}); err != nil && ctx.Err() == nil {
				e.t.Errorf("approver: %v", err)
			}
			limit := time.Duration(e.limit.Load())
			if limit == 0 || !enrollment.IsApproved(csr) || len(csr.Status.Certificate) > 0 {
				continue
			}
			if csr.Status.Certificate, err = s.sign(csr, limit); err != nil {
				e.t.Error(err)
				continue
			}
			if signed, err := csrs.UpdateStatus(ctx, csr, metav1.UpdateOptions{}); err == nil {
				e.seen.Store(signed)
			} else if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) && ctx.Err() == nil {
				e.t.Error(err)
			}
		}
	}
}

// preflight runs the command as a user would and checks that it leaves no
// request behind.
func (e *preflightEnv) preflight(ctx context.Context, kubeconfig string, args ...string) (string, error) {
	e.t.Helper()
	var out bytes.Buffer
	cmd := NewCommand(&Options{Out: &out, PollInterval: 20 * time.Millisecond})
	cmd.SetArgs(append([]string{"preflight", "--kubeconfig", kubeconfig}, args...))
	err := cmd.ExecuteContext(ctx)
	l, lerr := e.kube.CertificatesV1().CertificateSigningRequests().List(context.Background(), metav1.ListOptions{})
	if lerr != nil {
		e.t.Fatal(lerr)
	}
	if len(l.Items) != 0 {
		e.t.Fatalf("%d requests left behind, first %s", len(l.Items), l.Items[0].Name)
	}
	return out.String(), err
}

func wantSigning(t *testing.T, out string, state requirementState) {
	t.Helper()
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, string(state)+" ") && strings.Contains(line, "The cluster signs") {
			return
		}
	}
	t.Fatalf("signing is not %s in:\n%s", state, out)
}

func (e *preflightEnv) applySwitchAccess(files ...string) {
	e.t.Helper()
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "switch-access", f))
		if err != nil {
			e.t.Fatal(err)
		}
		for doc := range strings.SplitSeq(string(data), "\n---") {
			obj, _, err := clientgoscheme.Codecs.UniversalDeserializer().Decode([]byte(doc), nil, nil)
			if err != nil {
				e.t.Fatalf("%s: %v", f, err)
			}
			if err := e.admin.Create(e.t.Context(), obj.(client.Object)); err != nil {
				e.t.Fatalf("%s: %v", f, err)
			}
		}
	}
}

func TestPreflightAgainstKubeAPIServer(t *testing.T) {
	e := newPreflightEnv(t)
	ctx := t.Context()
	const day = 24 * time.Hour
	e.applySwitchAccess("switch_policy.yaml", "approver_rbac_policy.yaml", "prioritylevel.yaml", "flowschema.yaml")
	if err := e.admin.Create(ctx, apiServerPod("kube-apiserver-a", "kube-apiserver", "--v=2")); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt", Namespace: "default"},
		Data: map[string]string{"ca.crt": string(e.env.Config.CAData)}}); err != nil {
		t.Fatal(err)
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); e.watchRequests(watchCtx, newSigner(t)) }()
	defer func() { stopWatch(); <-done }()
	// The serving certificate of envtest has the name localhost.
	apiURL := "https://localhost:" + e.env.ControlPlane.APIServer.Port

	t.Run("everything met", func(t *testing.T) {
		e.limit.Store(int64(365 * day))
		// The seats appear once kube-apiserver has digested the new level.
		var out string
		var err error
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if out, err = e.preflight(ctx, e.kubeconfig, "--sign-test-certificate", "--switches", "50", "--enrollment-apiserver-url", apiURL); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		wantSigning(t, out, requirementMet)
		if !strings.Contains(out, "5 met, 0 not met, 1 not checked") {
			t.Fatalf("unexpected summary:\n%s", out)
		}
		csr := e.seen.Load()
		if len(csr.Status.Certificate) == 0 || enrollment.IsDenied(csr) {
			t.Fatalf("request not signed: %+v", csr.Status.Conditions)
		}
		if kind := enrollment.ClassifyCSR(csr, "preflight-admin"); kind != enrollment.CSRNotOurs {
			t.Fatalf("the CSR approver takes the request for %v", kind)
		}
		body := strings.Split(string(csr.Status.Certificate), "\n")[1]
		if strings.Contains(out, body) || strings.Contains(out, "BEGIN") || strings.Contains(out, "PRIVATE") {
			t.Fatalf("key or certificate printed:\n%s", out)
		}
		// The user of the certificate may do nothing beyond what every
		// authenticated user may.
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: csr.Name, Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "get", Group: "sonic.k8c.io", Resource: "switches"}}}
		if err := e.admin.Create(ctx, review); err != nil || review.Status.Allowed {
			t.Fatalf("the test user may read switches (%v)", err)
		}
	})

	t.Run("the lifetime of the certificate counts, not the requested one", func(t *testing.T) {
		e.limit.Store(int64(7 * day))
		out, err := e.preflight(ctx, e.kubeconfig, "--sign-test-certificate")
		if !errors.Is(err, ErrRequirementNotMet) {
			t.Fatalf("%v\n%s", err, out)
		}
		wantSigning(t, out, requirementNotMet)
		if !strings.Contains(out, "7.0 days") || !strings.Contains(out, "--cluster-signing-duration") {
			t.Fatal(out)
		}
	})

	t.Run("no signer", func(t *testing.T) {
		e.limit.Store(0)
		p := newPreflight(e.kube, preflightFlags{signTest: true}, &bytes.Buffer{}, 20*time.Millisecond)
		p.signingTimeout = 300 * time.Millisecond
		f, leftover := p.checkSigning(ctx)
		wantFinding(t, f, requirementNotMet, "not signed within")
		if leftover != nil {
			t.Fatal(leftover)
		}
	})

	// Interrupted while it waits for the signer: by a cancelled context, as
	// main does on Ctrl-C, and by a real SIGTERM.
	for name, interrupt := range map[string]func(context.CancelFunc){
		"interrupted":  func(cancel context.CancelFunc) { cancel() },
		"SIGTERM sent": func(context.CancelFunc) { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) },
	} {
		t.Run(name, func(t *testing.T) {
			e.limit.Store(0)
			e.seen.Store(nil)
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				for runCtx.Err() == nil {
					if csr := e.seen.Load(); csr != nil && enrollment.IsApproved(csr) {
						interrupt(cancel)
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			out, err := e.preflight(runCtx, e.kubeconfig, "--sign-test-certificate")
			if !errors.Is(err, ErrRequirementNotChecked) {
				t.Fatalf("%v\n%s", err, out)
			}
			wantSigning(t, out, requirementNotChecked)
			if !strings.Contains(out, "interrupted") {
				t.Fatal(out)
			}
		})
	}

	t.Run("read-only by default", func(t *testing.T) {
		e.seen.Store(nil)
		out, err := e.preflight(ctx, e.kubeconfig)
		if !errors.Is(err, ErrRequirementNotChecked) {
			t.Fatalf("%v\n%s", err, out)
		}
		wantSigning(t, out, requirementNotChecked)
		if csr := e.seen.Load(); csr != nil {
			t.Fatalf("created %s without --sign-test-certificate", csr.Name)
		}
	})

	t.Run("no permissions", func(t *testing.T) {
		e.seen.Store(nil)
		out, err := e.preflight(ctx, e.userKubeconfig("nobody"), "--sign-test-certificate", "--switches", "5", "--enrollment-apiserver-url", apiURL)
		if !errors.Is(err, ErrRequirementNotChecked) || !strings.Contains(out, "0 met, 0 not met, 6 not checked") {
			t.Fatalf("%v\n%s", err, out)
		}
		if csr := e.seen.Load(); csr != nil {
			t.Fatalf("created %s", csr.Name)
		}
	})

	t.Run("may not delete, so does not create", func(t *testing.T) {
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "no-delete"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"certificates.k8s.io"}, Resources: []string{"certificatesigningrequests", "certificatesigningrequests/approval"}, Verbs: []string{"create", "get", "update"}},
			{APIGroups: []string{"certificates.k8s.io"}, Resources: []string{"signers"}, Verbs: []string{"approve"}},
		}}
		binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "no-delete"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "no-delete"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "no-delete"}}}
		for _, o := range []client.Object{role, binding} {
			if err := e.admin.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		file := e.userKubeconfig("no-delete")
		var out string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			e.seen.Store(nil)
			out, _ = e.preflight(ctx, file, "--sign-test-certificate")
			if strings.Contains(out, "no permission to delete certificatesigningrequests\n") {
				break
			}
		}
		if !strings.Contains(out, "no permission to delete certificatesigningrequests\n") || e.seen.Load() != nil {
			t.Fatalf("created %v:\n%s", e.seen.Load(), out)
		}
	})

	t.Run("another binding of system:authenticated", func(t *testing.T) {
		b := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "addon"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"}}}
		if err := e.admin.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
		out, err := e.preflight(ctx, e.kubeconfig)
		if !errors.Is(err, ErrRequirementNotMet) || !strings.Contains(out, "ClusterRoleBinding addon -> ClusterRole view") {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}
