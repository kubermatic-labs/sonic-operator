// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// lagL3TrafficGrammar accepts the ACL, QoS and buffer profile list rows that
// can stay next to a routed interface or a LAG member. lagL3PortFree calls it
// for rows that do not name the interface; it accepts a row only when that is
// proof enough: every port the row selects is spelled out and exists, and no
// other field can name one. Aliases, ranges, selectors such as "all" or
// "global" and unknown fields are refused.
func lagL3TrafficGrammar(db vlanChangeDB, key string, fields map[string]string) error {
	parts := strings.Split(key, "|")
	table := parts[0]
	want := 2
	if table == "ACL_RULE" || table == "QUEUE" {
		want = 3
	}
	if len(parts) != want || slices.Contains(parts, "") || len(fields) == 0 {
		return fmt.Errorf("unsupported %s grammar", table)
	}
	switch table {
	case "ACL_TABLE", "ACL_RULE":
		return lagL3ACLGrammar(db, parts, fields)
	case "SCHEDULER":
		if !qosNamePattern.MatchString(parts[1]) {
			return fmt.Errorf("invalid SCHEDULER name")
		}
		return lagL3SchedulerRow(fields)
	case "PORT_QOS_MAP":
		return lagL3PortQoSGrammar(db, parts[1], fields)
	case "QUEUE":
		if err := lagL3PortList(db, parts[1], false); err != nil {
			return err
		}
		lo, hi, ranged := strings.Cut(parts[2], "-")
		if !ranged {
			hi = lo
		}
		first, e1 := qosNumber(lo, math.MaxUint32)
		last, e2 := qosNumber(hi, math.MaxUint32)
		if e1 != nil || e2 != nil || first > last {
			return fmt.Errorf("invalid QUEUE index")
		}
		if len(fields) != 1 || !qosNamePattern.MatchString(fields["scheduler"]) {
			return fmt.Errorf("unsupported QUEUE fields")
		}
		return lagL3SchedulerRow(db["SCHEDULER|"+fields["scheduler"]])
	case "BUFFER_PORT_INGRESS_PROFILE_LIST", "BUFFER_PORT_EGRESS_PROFILE_LIST":
		if err := lagL3PortList(db, parts[1], false); err != nil {
			return err
		}
		direction := "ingress"
		if table == "BUFFER_PORT_EGRESS_PROFILE_LIST" {
			direction = "egress"
		}
		// The "@" marks a list written by SONiC's own configuration tools.
		profiles := fields["profile_list"] + fields["profile_list@"]
		if len(fields) != 1 || profiles == "" {
			return fmt.Errorf("unsupported %s fields", table)
		}
		for _, profile := range strings.Split(profiles, ",") {
			if err := bufferProfileRow(db, db["BUFFER_PROFILE|"+profile], direction); err != nil {
				return err
			}
		}
		return nil
	}
	if _, known := qosMapDefinition(table); !known || !qosNamePattern.MatchString(parts[1]) {
		return fmt.Errorf("unsupported %s grammar", table)
	}
	return qosValidateMap(table, fields)
}

// lagL3PortList checks a comma-separated list of existing ports, and of
// existing port channels when lags is set.
func lagL3PortList(db vlanChangeDB, list string, lags bool) error {
	for _, port := range strings.Split(list, ",") {
		if _, ethernet := ethernetNumber(port); !ethernet && (!lags || !lagL3PortChannelName.MatchString(port)) {
			return fmt.Errorf("unsupported port selector %q", port)
		}
		if err := lagL3InterfaceExists(db, port); err != nil {
			return err
		}
	}
	return nil
}

func lagL3PortQoSGrammar(db vlanChangeDB, ports string, fields map[string]string) error {
	if err := lagL3PortList(db, ports, false); err != nil {
		return err
	}
	tables := map[string]string{}
	for _, kind := range qosMapKinds {
		tables[kind.field] = kind.table
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		table, known := tables[field]
		if !known {
			return fmt.Errorf("unsupported PORT_QOS_MAP field %s", field)
		}
		if err := qosValidateMap(table, db[table+"|"+fields[field]]); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

// lagL3SchedulerRow is qosValidateScheduler for a row that may come from
// another writer and leave out meter_type, which SONiC then defaults.
func lagL3SchedulerRow(fields map[string]string) error {
	if len(fields) == 0 {
		return fmt.Errorf("missing SCHEDULER")
	}
	row := maps.Clone(fields)
	if _, set := row["meter_type"]; !set {
		row["meter_type"] = "bytes"
	}
	return qosValidateScheduler(row)
}

// lagL3ACLGrammar accepts tables bound to nothing, to control plane services
// or to existing ports and port channels, and the match fields and actions
// that select no other interface. Redirect and mirror actions can, so a rule
// with one is refused.
func lagL3ACLGrammar(db vlanChangeDB, parts []string, fields map[string]string) error {
	if parts[0] == "ACL_RULE" && len(db["ACL_TABLE|"+parts[1]]) == 0 {
		return fmt.Errorf("missing ACL_TABLE")
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		value := fields[field]
		if parts[0] == "ACL_TABLE" {
			switch field {
			case "type", "stage", "policy_desc", "services@":
			case "ports@":
				if value == "" {
					continue
				}
				if err := lagL3PortList(db, value, true); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unsupported ACL_TABLE field %s", field)
			}
			continue
		}
		switch field {
		case "PRIORITY", "IP_TYPE", "ETHER_TYPE", "SRC_IP", "DST_IP", "SRC_IPV6", "DST_IPV6", "IP_PROTOCOL", "NEXT_HEADER",
			"L4_SRC_PORT", "L4_DST_PORT", "L4_SRC_PORT_RANGE", "L4_DST_PORT_RANGE", "TCP_FLAGS", "DSCP":
		case "PACKET_ACTION":
			if value != "FORWARD" && value != "DROP" && value != "ACCEPT" {
				return fmt.Errorf("unsupported ACL_RULE PACKET_ACTION")
			}
		case "IN_PORTS", "OUT_PORTS":
			if err := lagL3PortList(db, value, false); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported ACL_RULE field %s", field)
		}
	}
	return nil
}
