// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// setup creates what the manager and the approver create for each switch, and
// a credential directory per switch as the switchlet keeps it.
func setup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	kubeconfig := fs.String("kubeconfig", "", "admin kubeconfig")
	count := fs.Int("count", 500, "number of switches")
	sample := fs.String("sample", "", "SwitchConfig manifest whose spec every switch gets")
	caCert := fs.String("ca-cert", "", "client CA certificate of the cluster")
	caKey := fs.String("ca-key", "", "client CA key of the cluster")
	dir := fs.String("credentials", "", "directory for the credentials, one subdirectory per switch")
	_ = fs.Parse(args)

	cfg, err := adminConfig(*kubeconfig)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*sample)
	if err != nil {
		return err
	}
	base := &api.SwitchConfig{}
	if err := yaml.UnmarshalStrict(data, base); err != nil {
		return err
	}
	ca, err := loadCA(*caCert, *caKey)
	if err != nil {
		return err
	}

	indexes := make(chan int)
	errs := make(chan error, *count)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for i := range indexes {
				if err := writeCredentials(ca, filepath.Join(*dir, switchName(i)), switchUser(i)); err != nil {
					errs <- err
					continue
				}
				for _, o := range switchObjects(i, base.Spec) {
					if err := client.IgnoreAlreadyExists(c.Create(ctx, o)); err != nil {
						errs <- fmt.Errorf("%T %s: %w", o, o.GetName(), err)
						break
					}
				}
			}
		})
	}
	for i := range *count {
		indexes <- i
	}
	close(indexes)
	wg.Wait()
	close(errs)
	return <-errs
}

// switchObjects are the objects of switch i. The rules are those of
// switchRules and renewalRules in internal/controller/switchaccess_controller.go.
// The cluster-scoped pair matters here because kube-apiserver's RBAC
// authorizer walks all ClusterRoleBindings for every request.
func switchObjects(i int, spec api.SwitchConfigSpec) []client.Object {
	name, user := switchName(i), switchUser(i)
	secret := map[string]string{}
	for _, k := range switchlet.ReferencedSecretKeys(&spec) {
		secret[k] = "not-a-secret"
	}
	meta := metav1.ObjectMeta{Name: name, Namespace: namespace}
	access := metav1.ObjectMeta{Name: "sonic-" + user, Namespace: namespace}
	renewal := metav1.ObjectMeta{Name: "sonic-switch-renewal:" + user[len("switch:"):]}
	subjects := []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}}
	return []client.Object{
		&api.SwitchConfig{ObjectMeta: meta, Spec: *spec.DeepCopy()},
		&corev1.Secret{ObjectMeta: meta, StringData: secret},
		&coordinationv1.Lease{ObjectMeta: meta},
		&rbacv1.Role{ObjectMeta: access, Rules: switchRules(name)},
		&rbacv1.RoleBinding{ObjectMeta: access, Subjects: subjects, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: access.Name}},
		&rbacv1.ClusterRole{ObjectMeta: renewal, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"certificates.k8s.io"}, Resources: []string{"certificatesigningrequests"},
			ResourceNames: []string{"sonic-switch-renewal-" + name}, Verbs: []string{"get", "list", "watch", "delete"},
		}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: renewal, Subjects: subjects, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: renewal.Name}},
	}
}

func switchRules(name string) []rbacv1.PolicyRule {
	rule := func(group, resource string, verbs ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: []string{name}, Verbs: verbs}
	}
	crd := api.GroupVersion.Group
	status := []string{"get", "update", "patch"}
	return []rbacv1.PolicyRule{
		rule(crd, "switchconfigs", "get", "list", "watch"), rule(crd, "switchconfigs/status", status...),
		rule("", "secrets", "get", "list", "watch"),
		rule(crd, "switchcommands", "get", "list", "watch"), rule(crd, "switchcommands/status", status...),
		rule(crd, "switchartifacts", "get", "list", "watch"), rule(crd, "switchartifacts/status", status...),
		rule("coordination.k8s.io", "leases", "get", "update"),
	}
}

func loadCA(certFile, keyFile string) (*tls.Certificate, error) {
	ca, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("client CA: %w", err)
	}
	if ca.Leaf == nil {
		if ca.Leaf, err = x509.ParseCertificate(ca.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &ca, nil
}

// signClient signs a client certificate with the cluster's CA. It bypasses
// the CSR API, which is not what these experiments measure.
func signClient(ca *tls.Certificate, pub any, user string) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: user, Organization: []string{switchGroup}},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true,
	}, ca.Leaf, pub, ca.PrivateKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func writeCredentials(ca *tls.Certificate, dir, user string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	creds, err := switchlet.OpenCredentials(dir)
	if err != nil {
		return err
	}
	key, err := creds.Key()
	if err != nil {
		return err
	}
	cert, err := signClient(ca, key.Public(), user)
	if err != nil {
		return err
	}
	return creds.Install(cert, user)
}

// clientCertificate returns a new client certificate for user.
func clientCertificate(ca *tls.Certificate, user string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if certPEM, err = signClient(ca, key.Public(), user); err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
