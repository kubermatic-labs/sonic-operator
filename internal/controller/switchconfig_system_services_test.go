// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func servicesFixture(policy api.NetworkManagementPolicy, change func(*api.SwitchSystemSpec)) *compileFixture {
	f := &compileFixture{switchName: "leaf1"}
	spec := api.SwitchSystemSpec{
		NetworkResourceSpec: f.common(policy),
		Syslog:              &api.SystemSyslog{Servers: []api.SystemSyslogServer{{Address: "2001:db8::10", Port: 1514, Protocol: "tcp", Severity: "warn"}, {Address: "192.0.2.10"}}},
		DNS:                 &api.SystemDNS{Servers: []string{"192.0.2.54", "192.0.2.53"}, ReplaceDHCP: true},
		TimeZone:            "Europe/Berlin",
	}
	if change != nil {
		change(&spec)
	}
	f.add(compileKindSystem, &api.SwitchSystem{ObjectMeta: om("leaf1-system"), Spec: spec})
	return f
}

// The syslog servers, the DNS servers and the time zone reach the
// SwitchConfig, in an order that does not depend on the object's.
func TestCompileSystemServices(t *testing.T) {
	r := compileSwitchConfig(1, servicesFixture(api.NetworkManagementPolicyManage, nil).sources, nil)
	if o := r.Outcomes["System/leaf1-system"]; !o.Compiled {
		t.Fatalf("%+v", o)
	}
	s := r.Spec.System
	if s == nil || s.TimeZone != "Europe/Berlin" || !slices.Equal(s.DNS.Servers, []string{"192.0.2.53", "192.0.2.54"}) || !s.DNS.ReplaceDHCP ||
		!slices.Equal(s.Syslog.Servers, []api.SystemSyslogServer{{Address: "192.0.2.10"}, {Address: "2001:db8::10", Port: 1514, Protocol: "tcp", Severity: "warn"}}) {
		t.Fatalf("%+v", s)
	}
	r = compileSwitchConfig(1, servicesFixture(api.NetworkManagementPolicyObserve, nil).sources, nil)
	if o := r.Outcomes["System/leaf1-system"]; !o.Observed || r.Spec.System != nil {
		t.Fatalf("an observed object is written: %+v %+v", o, r.Spec.System)
	}
	r = compileSwitchConfig(1, servicesFixture(api.NetworkManagementPolicyManage, func(s *api.SwitchSystemSpec) { s.Syslog.Servers[0].Address = "log.example.com" }).sources, nil)
	if o := r.Outcomes["System/leaf1-system"]; o.Compiled || !strings.Contains(o.Message, "syslog and DNS servers must be unicast IP addresses") {
		t.Fatalf("%+v", o)
	}
}

// A switchlet that does not know the settings ignores them and reports the
// generation as applied: the object must not say so.
func TestSystemServicesNeedTheCapability(t *testing.T) {
	source := func(change func(*api.SwitchSystemSpec)) compileSource {
		return servicesFixture(api.NetworkManagementPolicyManage, change).sources[0]
	}
	p := &switchletObjects{sw: &api.Switch{}, config: &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Status: api.SwitchConfigStatus{AppliedGeneration: 2, Driver: &api.SwitchConfigDriverStatus{Capabilities: []string{"system"}}}}}
	if c := p.applied(source(nil), compiledOutcome()); c.Status != metav1.ConditionFalse || c.Reason != appliedReasonNotSupported || !strings.Contains(c.Message, "Upgrade") {
		t.Fatalf("%+v", c)
	}
	ntp := source(func(s *api.SwitchSystemSpec) {
		s.NTP, s.Syslog, s.DNS, s.TimeZone = &api.SystemNTP{}, nil, nil, ""
	})
	if c := p.applied(ntp, compiledOutcome()); c.Status != metav1.ConditionTrue {
		t.Fatalf("NTP alone: %+v", c)
	}
	p.config.Status.Driver.Capabilities = append(p.config.Status.Driver.Capabilities, api.SwitchConfigCapabilitySystemServices)
	if c := p.applied(source(nil), compiledOutcome()); c.Status != metav1.ConditionTrue {
		t.Fatalf("%+v", c)
	}
}
