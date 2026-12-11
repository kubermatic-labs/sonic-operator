// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The join token Secret. It holds the SHA-256 of the token, never the token,
// together with what the token is bound to and whether it was redeemed.
const (
	TokenSecretType = corev1.SecretType("sonic.k8c.io/join-token")

	tokenSecretLabel = "sonic.k8c.io/join-token"

	keyTokenHash              = "tokenHash"
	keySerialNumber           = "serialNumber"
	keyMACAddress             = "macAddress"
	keyProvisioningGeneration = "provisioningGeneration"
	keyWindow                 = "window"
	keyExpiresAt              = "expiresAt"
	keyIssuedAt               = "issuedAt"
	keyRedeemedAt             = "redeemedAt"
	keyCSRHash                = "csrHash"
	keyCSRName                = "csrName"

	tokenBytes = 32
)

// newToken returns a random join token and its hash.
func newToken() (token string, hash string, err error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generating join token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// tokenMatches compares a presented token with a stored hash in constant time.
func tokenMatches(presented, storedHash string) bool {
	stored, err := hex.DecodeString(storedHash)
	if err != nil || len(stored) != sha256.Size {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(sum[:], stored) == 1
}

// NormalizeMAC returns a MAC address in lower-case colon notation.
func NormalizeMAC(mac string) (string, error) {
	hw, err := net.ParseMAC(strings.TrimSpace(mac))
	if err != nil {
		return "", err
	}
	return hw.String(), nil
}

// tokenRecord is the decoded content of a join token Secret.
type tokenRecord struct {
	TokenHash              string
	SerialNumber           string
	MACAddress             string
	ProvisioningGeneration int64
	Window                 string
	ExpiresAt              time.Time
	IssuedAt               time.Time
	RedeemedAt             time.Time
	CSRHash                string
	CSRName                string
}

func (t *tokenRecord) redeemed() bool { return !t.RedeemedAt.IsZero() }

func decodeTokenSecret(s *corev1.Secret) (*tokenRecord, error) {
	if s.Type != TokenSecretType {
		return nil, fmt.Errorf("secret %s/%s has type %q, not %q", s.Namespace, s.Name, s.Type, TokenSecretType)
	}
	d := func(k string) string { return string(s.Data[k]) }
	gen, err := strconv.ParseInt(d(keyProvisioningGeneration), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: invalid %s: %w", s.Namespace, s.Name, keyProvisioningGeneration, err)
	}
	r := &tokenRecord{
		TokenHash: d(keyTokenHash), SerialNumber: d(keySerialNumber), MACAddress: d(keyMACAddress),
		ProvisioningGeneration: gen, Window: d(keyWindow), CSRHash: d(keyCSRHash), CSRName: d(keyCSRName),
	}
	for key, dst := range map[string]*time.Time{keyExpiresAt: &r.ExpiresAt, keyIssuedAt: &r.IssuedAt, keyRedeemedAt: &r.RedeemedAt} {
		if d(key) == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, d(key))
		if err != nil {
			return nil, fmt.Errorf("secret %s/%s: invalid %s: %w", s.Namespace, s.Name, key, err)
		}
		*dst = t
	}
	return r, nil
}

func encodeTokenSecret(s *corev1.Secret, r *tokenRecord) {
	ts := func(t time.Time) []byte {
		if t.IsZero() {
			return nil
		}
		return []byte(t.UTC().Format(time.RFC3339Nano))
	}
	s.Type = TokenSecretType
	s.Data = map[string][]byte{
		keyTokenHash:              []byte(r.TokenHash),
		keySerialNumber:           []byte(r.SerialNumber),
		keyMACAddress:             []byte(r.MACAddress),
		keyProvisioningGeneration: []byte(strconv.FormatInt(r.ProvisioningGeneration, 10)),
		keyWindow:                 []byte(r.Window),
		keyExpiresAt:              ts(r.ExpiresAt),
		keyIssuedAt:               ts(r.IssuedAt),
	}
	if r.redeemed() {
		s.Data[keyRedeemedAt] = ts(r.RedeemedAt)
		s.Data[keyCSRHash] = []byte(r.CSRHash)
		s.Data[keyCSRName] = []byte(r.CSRName)
	}
}

// newTokenSecret returns the join token Secret skeleton for a switch, owned
// by the Switch so that it is garbage collected with it.
func newTokenSecret(namespace string, sw *api.Switch) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      sw.Name,
		Labels:    map[string]string{tokenSecretLabel: "true", "app.kubernetes.io/managed-by": "sonic-operator"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: sw.Name, UID: sw.UID,
		}},
	}}
}

// IsTokenSecret reports whether a Secret is a join token Secret of the switch.
func IsTokenSecret(s *corev1.Secret, sw *api.Switch) bool {
	if s.Type != TokenSecretType || s.Labels[tokenSecretLabel] != "true" {
		return false
	}
	for _, o := range s.OwnerReferences {
		if o.Kind == "Switch" && o.APIVersion == api.GroupVersion.String() && o.UID == sw.UID {
			return true
		}
	}
	return false
}

// TokenSecretWindow returns the window a join token Secret was issued for.
func TokenSecretWindow(s *corev1.Secret) string {
	return string(s.Data[keyWindow])
}
