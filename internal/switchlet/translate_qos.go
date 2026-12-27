// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// aclStageIngress is the only ACL stage the agent writes: the ACLPolicy
// request has no stage, and an empty stage cannot come from the schema.
const aclStageIngress = "Ingress"

// unsupportedACLTables names the ACL tables of spec that no ACLPolicy request
// can express. Sending one without its stage would filter the wrong traffic.
func unsupportedACLTables(spec *api.SwitchConfigSpec) []string {
	var parts []string
	for _, t := range spec.ACLTables {
		if t.Stage != aclStageIngress {
			parts = append(parts, "aclTables["+string(t.Name)+"].stage "+t.Stage)
		}
	}
	return parts
}

// addTraffic adds the ACL, QoS and buffer entries of spec, in the order of
// the push delivery: every object follows the ones it refers to. An owner
// depends on the target push delivery claims for the kind, so a binding of
// another port, queue range or priority group range is another object.
//
//nolint:gocyclo // One loop per kind, in delivery order.
func addTraffic(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add func(kind, target string, spec any) error) error {
	for _, t := range spec.ACLTables {
		s := &api.SwitchACLPolicySpec{NetworkResourceSpec: common, Name: t.Name, Family: t.Family, DefaultAction: t.DefaultAction, Rules: append([]api.ACLRule{}, t.Rules...)}
		if err := add("ACLPolicy", string(t.Name), s); err != nil {
			return err
		}
	}
	for _, t := range spec.ACLTables {
		if len(t.Interfaces) == 0 {
			continue // a policy without a binding stays unbound
		}
		s := &api.SwitchACLBindingSpec{NetworkResourceSpec: common, Policy: t.Name, Interfaces: append([]string(nil), t.Interfaces...)}
		if err := add("ACLBinding", string(t.Name), s); err != nil {
			return err
		}
	}
	if q := spec.QoS; q != nil {
		for _, m := range q.Maps {
			s := &api.SwitchQoSMapSpec{NetworkResourceSpec: common, Name: m.Name, Type: m.Type, Entries: append([]api.QoSMapEntry(nil), m.Entries...)}
			if err := add("QoSMap", m.Type+"/"+string(m.Name), s); err != nil {
				return err
			}
		}
		for _, c := range q.Schedulers {
			s := &api.SwitchSchedulerSpec{NetworkResourceSpec: common, Name: c.Name, Algorithm: c.Algorithm, Weight: c.Weight, MeterType: c.MeterType,
				CommittedRate: toUint64(c.CommittedRate), PeakRate: toUint64(c.PeakRate), CommittedBurst: toUint64(c.CommittedBurst), PeakBurst: toUint64(c.PeakBurst)}
			if s.MeterType == "" {
				s.MeterType = "Bytes"
			}
			if err := add("Scheduler", string(c.Name), s); err != nil {
				return err
			}
		}
	}
	for _, p := range spec.Ports {
		q := p.QoS
		if q == nil || (q.DSCPToTC == "" && q.Dot1pToTC == "" && q.TCToQueue == "" && q.TCToPriorityGroup == "" && len(q.Queues) == 0) {
			continue // nothing is bound
		}
		s := &api.SwitchQoSBindingSpec{NetworkResourceSpec: common, InterfaceName: p.Name, DSCPToTC: q.DSCPToTC, Dot1pToTC: q.Dot1pToTC,
			TCToQueue: q.TCToQueue, TCToPriorityGroup: q.TCToPriorityGroup, Queues: append([]api.QoSQueueBinding(nil), q.Queues...)}
		if err := add("QoSBinding", p.Name, s); err != nil {
			return err
		}
	}
	return addBuffers(spec, common, add)
}

func addBuffers(spec *api.SwitchConfigSpec, common api.NetworkResourceSpec, add func(kind, target string, spec any) error) error {
	if b := spec.Buffers; b != nil {
		for _, p := range b.Pools {
			s := &api.SwitchBufferPoolSpec{NetworkResourceSpec: common, Name: p.Name, Type: p.Type, Mode: p.Mode, Size: toUint64(&p.Size), Xoff: toUint64(p.Xoff)}
			if err := add("BufferPool", string(p.Name), s); err != nil {
				return err
			}
		}
		for _, p := range b.Profiles {
			s := &api.SwitchBufferProfileSpec{NetworkResourceSpec: common, Name: p.Name, Pool: p.Pool, Size: toUint64(&p.Size), DynamicThreshold: p.DynamicThreshold,
				StaticThreshold: toUint64(p.StaticThreshold), Xon: toUint64(p.Xon), Xoff: toUint64(p.Xoff), XonOffset: toUint64(p.XonOffset)}
			if err := add("BufferProfile", string(p.Name), s); err != nil {
				return err
			}
		}
	}
	for _, p := range spec.Ports {
		if p.Buffers == nil {
			continue
		}
		for _, g := range p.Buffers.PriorityGroups {
			s := &api.SwitchBufferPGSpec{NetworkResourceSpec: common, InterfaceName: p.Name, Range: g.Range, Profile: g.Profile}
			if err := add("BufferPG", p.Name+"/"+g.Range, s); err != nil {
				return err
			}
		}
	}
	for _, p := range spec.Ports {
		if p.Buffers == nil {
			continue
		}
		for _, q := range p.Buffers.Queues {
			s := &api.SwitchBufferQueueSpec{NetworkResourceSpec: common, InterfaceName: p.Name, Range: q.Range, Profile: q.Profile}
			if err := add("BufferQueue", p.Name+"/"+q.Range, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// toUint64 converts a value the schema keeps non-negative. A negative one
// becomes larger than the agent accepts, which refuses it.
func toUint64(v *int64) *uint64 {
	if v == nil {
		return nil
	}
	u := uint64(*v)
	return &u
}
