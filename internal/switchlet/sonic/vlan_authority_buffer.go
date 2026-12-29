// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// bufferBindingRow validates one BUFFER_PG or BUFFER_QUEUE row for one of its
// ports, together with the profile and the pool the row refers to.
func bufferBindingRow(db vlanChangeDB, table, port, index string, fields map[string]string) error {
	if _, valid := ethernetNumber(port); !valid || db["PORT|"+port] == nil {
		return fmt.Errorf("buffer/QoS binding requires an existing canonical physical port")
	}
	maxIndex, direction := uint64(7), "ingress"
	switch table {
	case "BUFFER_PG":
	case "BUFFER_QUEUE":
		if db["DEVICE_METADATA|localhost"]["switch_type"] == "voq" {
			return fmt.Errorf("VOQ buffer bindings are not qualified")
		}
		maxIndex, direction = 15, "egress"
	default:
		return fmt.Errorf("unsupported buffer/QoS dependency table")
	}
	if len(fields) != 1 || !vlanAuthorityBufferName(fields["profile"]) {
		return fmt.Errorf("unsupported buffer binding grammar or fields")
	}
	indices := strings.Split(index, "-")
	if len(indices) > 2 || !vlanAuthorityBufferUint(indices[0], maxIndex) {
		return fmt.Errorf("invalid buffer binding index")
	}
	if len(indices) == 2 {
		if !vlanAuthorityBufferUint(indices[1], maxIndex) {
			return fmt.Errorf("invalid buffer binding range")
		}
		start, _ := strconv.Atoi(indices[0])
		end, _ := strconv.Atoi(indices[1])
		if start > end {
			return fmt.Errorf("reversed buffer binding range")
		}
	}
	return bufferProfileRow(db, db["BUFFER_PROFILE|"+fields["profile"]], direction)
}

// bufferProfileRow validates a BUFFER_PROFILE row and the pool it refers to. An
// empty direction accepts ingress and egress pools.
func bufferProfileRow(db vlanChangeDB, profile map[string]string, direction string) error {
	if !vlanAuthorityBufferName(profile["pool"]) || !vlanAuthorityBufferUint(profile["size"], ^uint64(0)) {
		return fmt.Errorf("missing or unsupported BUFFER_PROFILE")
	}
	pool := db["BUFFER_POOL|"+profile["pool"]]
	if err := bufferPoolRow(pool); err != nil {
		return err
	}
	if direction != "" && pool["type"] != direction {
		return fmt.Errorf("wrong-direction BUFFER_POOL")
	}
	threshold := pool["mode"] + "_th"
	switch pool["mode"] {
	case "static":
		if !vlanAuthorityBufferUint(profile[threshold], ^uint64(0)) {
			return fmt.Errorf("missing or invalid buffer static threshold")
		}
	case "dynamic":
		value := profile[threshold]
		n, err := strconv.ParseInt(value, 10, 32)
		if err != nil || n < -8 || n > 7 || strconv.FormatInt(n, 10) != value {
			return fmt.Errorf("missing or invalid buffer dynamic threshold")
		}
	}
	for _, field := range slices.Sorted(maps.Keys(profile)) {
		switch field {
		case "pool", "size", threshold:
		case "xon", "xoff", "xon_offset":
			if pool["type"] != "ingress" || !vlanAuthorityBufferUint(profile[field], ^uint64(0)) {
				return fmt.Errorf("invalid BUFFER_PROFILE %s", field)
			}
		default:
			return fmt.Errorf("unsupported BUFFER_PROFILE field %s", field)
		}
	}
	return nil
}

// bufferPoolRow validates a BUFFER_POOL row.
func bufferPoolRow(pool map[string]string) error {
	if (pool["type"] != "ingress" && pool["type"] != "egress") || !vlanAuthorityBufferUint(pool["size"], ^uint64(0)) {
		return fmt.Errorf("missing or invalid BUFFER_POOL")
	}
	if pool["mode"] != "static" && pool["mode"] != "dynamic" {
		return fmt.Errorf("unsupported BUFFER_POOL mode")
	}
	for _, field := range slices.Sorted(maps.Keys(pool)) {
		switch field {
		case "type", "mode", "size":
		case "xoff":
			if !vlanAuthorityBufferUint(pool[field], ^uint64(0)) {
				return fmt.Errorf("invalid BUFFER_POOL xoff")
			}
		default:
			return fmt.Errorf("unsupported BUFFER_POOL field %s", field)
		}
	}
	return nil
}

var bufferNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func vlanAuthorityBufferName(name string) bool {
	return len(name) <= 128 && name != "NULL" && bufferNamePattern.MatchString(name)
}

func vlanAuthorityBufferUint(value string, max uint64) bool {
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && n <= max && strconv.FormatUint(n, 10) == value
}
