// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"math/big"
	"strings"
	"testing"
	"time"
)

func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestEnrollmentFlags(t *testing.T) {
	ca := testCA(t)
	parse := func(args ...string) *enrollmentFlags {
		t.Helper()
		f := &enrollmentFlags{readFile: func(string) ([]byte, error) { return ca, nil }}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}

	f := parse("--enable-enrollment")
	if f.window != 30*time.Minute || f.namespace != "sonic-enrollment" {
		t.Fatalf("defaults: window %v namespace %q", f.window, f.namespace)
	}
	if _, err := f.ztpOptions(nil, ca, ""); err == nil {
		t.Error("accepted a missing --enrollment-apiserver-url")
	}

	opts, err := parse("--enrollment-apiserver-url=https://api.example:6443").ztpOptions(nil, ca, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(opts.APIServerCABundle) != string(ca) || opts.Switchlet != nil {
		t.Errorf("unexpected options %+v", opts)
	}

	opts, err = parse("--enrollment-apiserver-url=https://api.example:6443", "--enrollment-apiserver-ca-file=/ca.pem",
		"--switchlet-artifact-digest=sha256:"+strings.Repeat("a", 64)).ztpOptions(nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Switchlet == nil || opts.Switchlet.Digest == "" {
		t.Errorf("switchlet artifact missing: %+v", opts)
	}

	for _, args := range [][]string{
		{"--enrollment-apiserver-url=http://api.example:6443"},
		{"--enrollment-apiserver-url=https://api.example:6443", "--switchlet-artifact-digest=sha256:short"},
		{"--enrollment-apiserver-url=https://api.example:6443", "--switchlet-artifact-url=https://x/y"},
	} {
		if _, err := parse(args...).ztpOptions(nil, ca, ""); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCSRApproverFlags(t *testing.T) {
	parse := func(args ...string) *enrollmentFlags {
		t.Helper()
		f := &enrollmentFlags{}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := parse(); f.csrApprover || f.validateApprover() != nil {
		t.Fatalf("the approver must be off by default and valid when off")
	}
	if err := parse("--enable-csr-approver").validateApprover(); err == nil || !strings.Contains(err.Error(), "--enable-enrollment") {
		t.Fatalf("approver without enrollment: got %v", err)
	}
	f := parse("--enable-enrollment", "--enable-csr-approver", "--csr-approver-enrollment-requester=system:serviceaccount:ns:prov")
	if err := f.validateApprover(); err != nil {
		t.Fatal(err)
	}
	if f.enrollmentRequester != "system:serviceaccount:ns:prov" {
		t.Fatalf("requester %q", f.enrollmentRequester)
	}
}
