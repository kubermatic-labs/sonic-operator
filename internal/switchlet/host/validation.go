// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
)

var ErrInvalid = errors.New("invalid typed host configuration")
var safeID = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]{1,256}$`)
var serverName = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]{0,251}[a-zA-Z0-9])?$`)

// StrictDecode rejects unknown AND duplicate fields at every nesting level.
func StrictDecode(data []byte, out any) error {
	return strictDecodeLimit(data, out, 64<<10)
}

func strictDecodeLimit(data []byte, out any, limit int) error {
	if len(data) == 0 || len(data) > limit {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	var value func() error
	value = func() error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{':
				seen := map[string]bool{}
				for d.More() {
					k, e := d.Token()
					if e != nil {
						return e
					}
					s, ok := k.(string)
					if !ok || seen[s] {
						return ErrInvalid
					}
					seen[s] = true
					if e = value(); e != nil {
						return e
					}
				}
			case '[':
				for d.More() {
					if e := value(); e != nil {
						return e
					}
				}
			default:
				return ErrInvalid
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	if err := value(); err != nil {
		return ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrInvalid
	}
	var tree any
	if json.Unmarshal(data, &tree) != nil || !canonicalFields(tree, reflect.TypeOf(out)) {
		return ErrInvalid
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) || d.Decode(out) != nil {
		return ErrInvalid
	}
	return nil
}

func canonicalFields(value any, t reflect.Type) bool {
	if t == nil {
		return false
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		object, ok := value.(map[string]any)
		if !ok {
			return true
		}
		fields := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue
			}
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			fields[name] = f.Type
		}
		for key, v := range object {
			field, ok := fields[key]
			if !ok || !canonicalFields(v, field) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		if values, ok := value.([]any); ok {
			for _, v := range values {
				if !canonicalFields(v, t.Elem()) {
					return false
				}
			}
		}
	case reflect.Map:
		if values, ok := value.(map[string]any); ok {
			for _, v := range values {
				if !canonicalFields(v, t.Elem()) {
					return false
				}
			}
		}
	}
	return true
}
func DecodeRequest(data []byte) (Request, error) {
	var r Request
	if err := StrictDecode(data, &r); err != nil {
		return r, err
	}
	return r, ValidateRequest(r)
}
func ValidateRequest(r Request) error {
	if !safeID.MatchString(r.Owner) || !safeID.MatchString(r.Target) || !safeID.MatchString(r.Revision) {
		return ErrInvalid
	}
	switch r.Kind {
	case "Management":
		if r.Management == nil || r.System != nil || r.RollbackSeconds < 30 || r.RollbackSeconds > 600 {
			return ErrInvalid
		}
		return ValidateManagement(*r.Management)
	case "System":
		if r.System == nil || r.Management != nil || r.RollbackSeconds != 0 {
			return ErrInvalid
		}
		return ValidateSystem(*r.System)
	default:
		return ErrInvalid
	}
}
func ValidateManagement(m Management) error {
	if m.Interface != "eth0" || len(m.Addresses) < 1 || len(m.Addresses) > 8 {
		return ErrInvalid
	}
	if m.MAC != "" && validateActiveMAC(m.MAC) != nil {
		return ErrInvalid
	}
	seen := map[netip.Addr]bool{}
	gateways := map[bool]string{}
	for _, a := range m.Addresses {
		p, e := netip.ParsePrefix(a.Prefix)
		if e != nil || p.String() != a.Prefix || p.Addr().Is4In6() || !p.Addr().IsGlobalUnicast() || seen[p.Addr()] {
			return ErrInvalid
		}
		seen[p.Addr()] = true
		if a.Gateway != "" {
			g, e := netip.ParseAddr(a.Gateway)
			if e != nil || g.String() != a.Gateway || g.Is4In6() || !g.IsGlobalUnicast() || g.Is4() != p.Addr().Is4() || !p.Contains(g) || g == p.Addr() {
				return ErrInvalid
			}
			if gateways[g.Is4()] != "" {
				return ErrInvalid
			}
			gateways[g.Is4()] = a.Gateway
		}
	}
	return nil
}

// An observed/restoration MAC is required even when desired MAC ownership is
// omitted. Keep canonical, nonzero, unicast validation shared with that spec.
func validateActiveMAC(value string) error {
	mac, err := net.ParseMAC(value)
	if err != nil || len(mac) != 6 || mac.String() != value || mac[0]&1 != 0 || value == "00:00:00:00:00:00" {
		return ErrInvalid
	}
	return nil
}

func validateRecoveryScope(scope RecoveryScope) error {
	if scope.MACOwned != nil && (*scope.MACOwned != (scope.Candidate.MAC != "")) {
		return ErrInvalid
	}
	if ValidateManagement(scope.Before.Management) != nil || ValidateManagement(scope.Candidate) != nil || validateActiveMAC(scope.Before.ActiveMAC) != nil {
		return ErrInvalid
	}
	// Historical records legitimately lack the separate pre-dispatch observation.
	if scope.ObservedActiveMAC != "" && validateActiveMAC(scope.ObservedActiveMAC) != nil {
		return ErrInvalid
	}
	return nil
}

func validateNTP(s NTP) error {
	n := normalizedNTP(s)
	for _, v := range []string{n.AdminState, n.DHCP, n.ServerRole} {
		if v != "enabled" && v != "disabled" {
			return ErrInvalid
		}
	}
	if n.SourceInterface != "eth0" {
		return ErrInvalid
	}
	if len(s.Servers) > 16 {
		return ErrInvalid
	}
	if m := s.MakeStep; m != nil && (m.ThresholdSeconds < 1 || m.ThresholdSeconds > 86400 || m.Limit < 1 || m.Limit > 10) {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, v := range s.Servers {
		a, e := netip.ParseAddr(v)
		if (e != nil && !serverName.MatchString(v)) || (e == nil && (!a.IsGlobalUnicast() || a.Is4In6())) || seen[v] {
			return ErrInvalid
		}
		seen[v] = true
	}
	return nil
}

func ValidateSystem(s System) error {
	if !needsProfile(s) && !hasServices(s) {
		return ErrInvalid
	}
	if err := validateServices(s); err != nil {
		return err
	}
	if s.NTP != nil {
		if err := validateNTP(*s.NTP); err != nil {
			return err
		}
	}
	if s.SNMP != nil {
		v := s.SNMP
		if !safeText(v.Location, 256) || !safeText(v.Contact, 256) || len(v.Community) > 128 {
			return ErrInvalid
		}
		for _, c := range string(v.Community) {
			if c < 33 || c > 126 || strings.ContainsRune(`"'\\#`, c) {
				return ErrInvalid
			}
		}
		if err := validateSNMPUsers(v.Users); err != nil {
			return err
		}
	}
	return nil
}

var snmpUserName = regexp.MustCompile(`^[A-Za-z0-9._-]{4,32}$`)

// Users are rendered as unquoted Net-SNMP tokens by the qualified template, so
// passphrases exclude whitespace, quoting/escape characters and comment marks,
// and additionally follow the SONiC YANG model (8..64, no '@' or ':').
func validateSNMPUsers(users []SNMPUser) error {
	if len(users) > 8 {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, u := range users {
		if !snmpUserName.MatchString(u.Name) || seen[u.Name] || u.AuthProtocol != "SHA" || !snmpPassphrase(u.AuthPassword) {
			return ErrInvalid
		}
		seen[u.Name] = true
		switch u.SecurityLevel {
		case SNMPAuthNoPriv:
			if u.PrivProtocol != "" || u.PrivPassword != "" {
				return ErrInvalid
			}
		case SNMPAuthPriv:
			if u.PrivProtocol != "AES" || !snmpPassphrase(u.PrivPassword) {
				return ErrInvalid
			}
		default:
			return ErrInvalid
		}
	}
	return nil
}
func snmpPassphrase(p Credential) bool {
	if len(p) < 8 || len(p) > 64 {
		return false
	}
	for _, c := range string(p) {
		if c < 33 || c > 126 || strings.ContainsRune(`"'\\#@:`, c) {
			return false
		}
	}
	return true
}
func normalizedNTP(n NTP) NTP {
	if n.AdminState == "" {
		n.AdminState = "enabled"
	}
	if n.DHCP == "" {
		n.DHCP = "enabled"
	}
	if n.ServerRole == "" {
		n.ServerRole = "disabled"
	}
	if n.SourceInterface == "" {
		n.SourceInterface = "eth0"
	}
	return n
}

func safeText(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, c := range s {
		if c < 32 || c > 126 || strings.ContainsRune(`"'\\`, c) {
			return false
		}
	}
	return true
}
