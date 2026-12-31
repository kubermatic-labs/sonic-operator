// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func evpnSessionSummary(raw []byte, s evpnPeerSpec) (bool, error) {
	var fields map[string]json.RawMessage
	if err := mlagJSON(raw, &fields, false); err != nil {
		return false, err
	}
	if fields["peers"] == nil {
		return false, nil
	}
	var peers map[string]map[string]json.RawMessage
	if err := json.Unmarshal(fields["peers"], &peers); err != nil {
		return false, err
	}
	peer := peers[s.Address]
	if peer == nil {
		return false, nil
	}
	var asn uint32
	var state string
	if err := json.Unmarshal(peer["remoteAs"], &asn); err != nil {
		return false, fmt.Errorf("EVPN peer ASN evidence missing")
	}
	if err := json.Unmarshal(peer["state"], &state); err != nil {
		return false, fmt.Errorf("EVPN peer session state missing")
	}
	return asn == s.RemoteASN && state == "Established", nil
}

func evpnPeerEstablished(ctx context.Context, s evpnPeerSpec) (bool, json.RawMessage, error) {
	raw, err := evpnRead(ctx, "exec", "bgp", "vtysh", "-c", "show bgp l2vpn evpn summary json")
	if err != nil {
		return evpnObservation(false, "EVPN session probe failed", nil, err)
	}
	ok, err := evpnSessionSummary(raw, s)
	if err == nil && ok {
		detail, e := evpnRead(ctx, "exec", "bgp", "vtysh", "-c", "show bgp neighbors "+s.Address+" json")
		if e != nil {
			return evpnObservation(false, "EVPN capability probe failed", nil, e)
		}
		ok, err = evpnNegotiated(detail, s)
	}
	evidence := map[string]any{"peer": s.Address, "established": ok}
	if err == nil && ok {
		received := evpnReceivedPrefixes(raw)
		evidence["receivedEVPNPrefixes"] = received
		two, three, e := evpnLocalRIB(ctx, received)
		switch {
		case ctx.Err() != nil:
			return evpnObservation(false, "EVPN route observation failed", evidence, ctx.Err())
		case e != nil:
			evidence["localEVPNRIBUnavailable"] = e.Error()
		default:
			evidence["localEVPNRIBType2"], evidence["localEVPNRIBType3"] = two, three
		}
	}
	return evpnObservation(ok, "EVPN AF session observation", evidence, err)
}

// evpnMaxRIBDump is the number of received EVPN prefixes up to which the
// observation of a peer reads the RIB. FRR prints about 1 KiB per route and
// serves nothing else meanwhile, and a probe reads at most 4 MiB.
const evpnMaxRIBDump = 2048

// evpnLocalRIB counts the type 2 and type 3 routes in the local RIB. The
// counts are diagnostic: how many routes the fabric has says nothing about
// the peer's configuration or session, so the caller reports an error and
// does not fail the peer for it.
func evpnLocalRIB(ctx context.Context, received uint64) (int, int, error) {
	if received > evpnMaxRIBDump {
		return 0, 0, fmt.Errorf("not counted: the peers sent %d EVPN prefixes, more than the %d up to which the RIB is read", received, evpnMaxRIBDump)
	}
	raw, err := evpnRead(ctx, "exec", "bgp", "vtysh", "-c", "show bgp l2vpn evpn route json")
	if err != nil {
		return 0, 0, err
	}
	return evpnRouteCounts(raw)
}

// evpnReceivedPrefixes sums the prefixes received from every EVPN peer in
// FRR's session summary.
func evpnReceivedPrefixes(raw []byte) uint64 {
	var summary struct {
		Peers map[string]struct {
			Received uint64 `json:"pfxRcd"`
		} `json:"peers"`
	}
	if json.Unmarshal(raw, &summary) != nil {
		return 0
	}
	var sum uint64
	for _, p := range summary.Peers {
		sum += p.Received
	}
	return sum
}

// FRR 10.4.1 route JSON groups prefixes by RD. Count prefixes, not paths;
// these local-RIB diagnostics do not assert a particular peer originated them.
func evpnRouteCounts(raw []byte) (int, int, error) {
	var groups map[string]json.RawMessage
	if err := mlagJSON(raw, &groups, false); err != nil {
		return 0, 0, err
	}
	two, three := 0, 0
	for rd, value := range groups {
		if evpnRD(rd) != nil {
			continue
		}
		var routes map[string]json.RawMessage
		if err := json.Unmarshal(value, &routes); err != nil {
			return 0, 0, err
		}
		for prefix, entry := range routes {
			if !strings.HasPrefix(prefix, "[2]:") && !strings.HasPrefix(prefix, "[3]:") {
				continue
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(entry, &object); err != nil {
				return 0, 0, err
			}
			if object["paths"] == nil {
				return 0, 0, fmt.Errorf("EVPN prefix lacks paths")
			}
			if strings.HasPrefix(prefix, "[2]:") {
				two++
			} else {
				three++
			}
		}
	}
	return two, three, nil
}

func evpnNegotiated(raw []byte, s evpnPeerSpec) (bool, error) {
	var neighbors map[string]map[string]json.RawMessage
	if err := mlagJSON(raw, &neighbors, false); err != nil {
		return false, err
	}
	n := neighbors[s.Address]
	if n == nil {
		return false, nil
	}
	var asn uint32
	var local, state string
	if json.Unmarshal(n["remoteAs"], &asn) != nil || json.Unmarshal(n["hostLocal"], &local) != nil || json.Unmarshal(n["bgpState"], &state) != nil {
		return false, fmt.Errorf("EVPN neighbor identity evidence incomplete")
	}
	var capabilities struct {
		Multiprotocol map[string]struct {
			Both bool `json:"advertisedAndReceived"`
		} `json:"multiprotocolExtensions"`
	}
	if err := json.Unmarshal(n["neighborCapabilities"], &capabilities); err != nil {
		return false, fmt.Errorf("EVPN neighbor capabilities unavailable")
	}
	return asn == s.RemoteASN && local == s.LocalAddress && state == "Established" && capabilities.Multiprotocol["l2VpnEvpn"].Both, nil
}
