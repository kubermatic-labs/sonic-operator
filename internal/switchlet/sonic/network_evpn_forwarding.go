// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Correlate a learned remote MAC through its VLAN bridge port and VTEP. This is
// programmed-state evidence; only endpoint packet capture proves delivery.
// keys are the ASIC_DB FDB entries of the MAC (asicFDB).
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func evpnRemoteFDBASIC(ctx context.Context, read qosRead, keys []string, tunnel, source string, vlan, vni uint32, mac, remote string) (bool, error) {
	address, err := net.ParseMAC(mac)
	if err != nil || len(address) != 6 {
		return false, fmt.Errorf("invalid remote MAC")
	}
	ip, err := routingAddress(remote, nil)
	if err != nil || !ip.Is4() {
		return false, fmt.Errorf("invalid remote VTEP")
	}
	mac = address.String()
	app, err := read.hash(ctx, "APPL_DB", fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:%s", vlan, mac))
	if err != nil {
		return false, err
	}
	if app["remote_vtep"] != remote || app["vni"] != fmt.Sprint(vni) {
		return false, nil
	}
	ok, err := evpnMapASIC(ctx, read, tunnel, source, vlan, vni)
	if err != nil || !ok {
		return false, err
	}
	local, localAttrs, err := evpnTunnelASIC(ctx, read, tunnel, source)
	if err != nil || local == "" {
		return false, err
	}
	for _, key := range keys {
		var identity struct {
			BVID   string `json:"bvid"`
			MAC    string `json:"mac"`
			Switch string `json:"switch_id"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(key, evpnASICPrefix+"FDB_ENTRY:")), &identity) != nil || !strings.EqualFold(identity.MAC, mac) {
			continue
		}
		row, err := read.hash(ctx, "ASIC_DB", evpnASICPrefix+"VLAN:"+identity.BVID)
		if err != nil {
			return false, err
		}
		if row["SAI_VLAN_ATTR_VLAN_ID"] != strconv.FormatUint(uint64(vlan), 10) {
			continue
		}
		if ok, err := qosTranslated(ctx, read, identity.BVID); err != nil || !ok {
			return false, err
		}
		fdb, err := read.hash(ctx, "ASIC_DB", key)
		if err != nil {
			return false, err
		}
		bridge := fdb["SAI_FDB_ENTRY_ATTR_BRIDGE_PORT_ID"]
		if ok, err := qosTranslated(ctx, read, bridge); err != nil || !ok {
			return false, err
		}
		port, err := read.hash(ctx, "ASIC_DB", evpnASICPrefix+"BRIDGE_PORT:"+bridge)
		if err != nil {
			return false, err
		}
		if port["SAI_BRIDGE_PORT_ATTR_TYPE"] != "SAI_BRIDGE_PORT_TYPE_TUNNEL" {
			return false, nil
		}
		tid := port["SAI_BRIDGE_PORT_ATTR_TUNNEL_ID"]
		if tid == local {
			return fdb["SAI_FDB_ENTRY_ATTR_ENDPOINT_IP"] == remote, nil
		}
		// P2P implementations use a dynamic destination tunnel derived from
		// this source VTEP. Match its shared mapper/underlay and actual DIP.
		if ok, err := qosTranslated(ctx, read, tid); err != nil || !ok {
			return false, err
		}
		attrs, err := read.hash(ctx, "ASIC_DB", evpnASICPrefix+"TUNNEL:"+tid)
		if err != nil {
			return false, err
		}
		return attrs["SAI_TUNNEL_ATTR_TYPE"] == "SAI_TUNNEL_TYPE_VXLAN" && attrs["SAI_TUNNEL_ATTR_ENCAP_SRC_IP"] == source && attrs["SAI_TUNNEL_ATTR_ENCAP_DST_IP"] == remote && attrs["SAI_TUNNEL_ATTR_UNDERLAY_INTERFACE"] == localAttrs["SAI_TUNNEL_ATTR_UNDERLAY_INTERFACE"] && attrs["SAI_TUNNEL_ATTR_DECAP_MAPPERS"] == localAttrs["SAI_TUNNEL_ATTR_DECAP_MAPPERS"], nil
	}
	return false, nil
}

// evpnSampleRows is the number of remote MAC addresses, and of remote VTEPs,
// that the observation of one mapping lists and correlates with the hardware.
// A busy fabric has thousands per VLAN; the rest is only counted.
const evpnSampleRows = 16

// vlanKeySample are the rows of one VLAN in an APPL_DB table: how many there
// are, and the first evpnSampleRows keys in lexical order.
type vlanKeySample struct {
	count int
	keys  []string
}

// add counts key and keeps it if it belongs to the sample. Redis can pass a
// key twice when it resizes the table during the scan. One within the sample
// is recognised, so a complete list has an exact count; the count of a
// truncated one can be too high then.
func (s *vlanKeySample) add(key string) {
	i, found := slices.BinarySearch(s.keys, key)
	if found {
		return
	}
	s.count++
	if i == evpnSampleRows {
		return
	}
	s.keys = slices.Insert(s.keys, i, key)
	s.keys = s.keys[:min(len(s.keys), evpnSampleRows)]
}

func (s *vlanKeySample) truncated() bool { return s.count > len(s.keys) }

// vlanSample returns the rows of a VLAN in the APPL_DB table, "<table>:Vlan<id>:…".
// Every pattern costs a scan of the whole database, routes and the MACs of
// all VLANs included, so one scan serves the mappings of all VLANs (#221). It
// keeps no more than the sample of each VLAN, whatever the size of the table.
func (c *cachedQoSRead) vlanSample(ctx context.Context, table string, vlan uint32) (*vlanKeySample, error) {
	vlans := c.samples[table]
	if vlans == nil {
		vlans = map[string]*vlanKeySample{}
		if err := c.read.scan(ctx, "APPL_DB", table+":Vlan*", func(key string) error {
			name, _, ok := strings.Cut(strings.TrimPrefix(key, table+":"), ":")
			if !ok {
				return nil
			}
			if vlans[name] == nil {
				vlans[name] = &vlanKeySample{}
			}
			vlans[name].add(key)
			return nil
		}); err != nil {
			return nil, err
		}
		if c.samples == nil {
			c.samples = map[string]map[string]*vlanKeySample{}
		}
		c.samples[table] = vlans
	}
	if s := vlans[fmt.Sprintf("Vlan%d", vlan)]; s != nil {
		return s, nil
	}
	return &vlanKeySample{}, nil
}

// asicFDB returns the ASIC_DB FDB entries of a sampled remote MAC, in any
// VLAN. One scan finds those of all sampled MACs and keeps no others: the
// table holds every MAC the switch knows, local ones too.
func (c *cachedQoSRead) asicFDB(ctx context.Context, mac string) ([]string, error) {
	if c.fdb == nil {
		found := map[string][]string{}
		for _, s := range c.samples[vxlanFDBTable] {
			for _, key := range s.keys {
				_, mac, _ := strings.Cut(strings.TrimPrefix(key, vxlanFDBTable+":"), ":")
				found[strings.ToLower(mac)] = nil
			}
		}
		if err := c.read.scan(ctx, "ASIC_DB", evpnASICPrefix+"FDB_ENTRY:*", func(key string) error {
			// The key is compact JSON. Decoding hundreds of thousands of
			// them takes longer than the scan; evpnRemoteFDBASIC decodes
			// those kept here.
			_, rest, _ := strings.Cut(key, `"mac":"`)
			mac, _, _ := strings.Cut(rest, `"`)
			mac = strings.ToLower(mac)
			if keys, sampled := found[mac]; sampled && !slices.Contains(keys, key) {
				found[mac] = append(keys, key)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		c.fdb = found
	}
	return c.fdb[strings.ToLower(mac)], nil
}

const (
	vxlanFDBTable       = "VXLAN_FDB_TABLE"
	vxlanRemoteVNITable = "VXLAN_REMOTE_VNI_TABLE"
)

// evpnEvidenceTime is how long one look may read remote state, for all of its
// mappings together. Verifying a mapping does not need that state, and the
// look has 15 s for everything. A variable for the tests.
var evpnEvidenceTime = 3 * time.Second

// evpnForwardingEvidence describes the remote MACs and VTEPs of one mapping,
// for the diff of a switch. It is diagnostic: nothing decides on it, because
// remote state never says whether this switch's configuration is right. A
// check that needs every row must not use it: the lists are samples, marked
// as truncated when they are not complete, and missing when reading them
// takes longer than evpnEvidenceTime. A failed read is still an error.
func evpnForwardingEvidence(ctx context.Context, read *cachedQoSRead, source string, ref evpnMapSpec) (map[string]any, error) {
	if read.evidenceEnd.IsZero() {
		read.evidenceEnd = time.Now().Add(evpnEvidenceTime)
	}
	limited, cancel := context.WithDeadline(ctx, read.evidenceEnd)
	defer cancel()
	out, err := evpnRemoteState(limited, read, source, ref)
	// Not limited.Err(): the connection has the same deadline, and can fail
	// just before the context does.
	if err != nil && !time.Now().Before(read.evidenceEnd) && ctx.Err() == nil {
		return map[string]any{"remoteStateUnavailable": fmt.Sprintf("reading the remote MAC addresses and VTEPs of the mappings took longer than %s", evpnEvidenceTime), "forwardingTested": false}, nil
	}
	return out, err
}

func evpnRemoteState(ctx context.Context, read *cachedQoSRead, source string, ref evpnMapSpec) (map[string]any, error) {
	fdb, err := read.vlanSample(ctx, vxlanFDBTable, ref.VLANID)
	if err != nil {
		return nil, err
	}
	entries := []map[string]any{}
	for _, key := range fdb.keys {
		row, err := read.hash(ctx, "APPL_DB", key)
		if err != nil {
			return nil, err
		}
		if len(row) == 0 {
			continue // aged out or withdrawn since the scan
		}
		mac := strings.TrimPrefix(key, fmt.Sprintf("%s:Vlan%d:", vxlanFDBTable, ref.VLANID))
		asic, err := read.asicFDB(ctx, mac)
		if err != nil {
			return nil, err
		}
		ok, err := evpnRemoteFDBASIC(ctx, read, asic, ref.Tunnel, source, ref.VLANID, ref.VNI, mac, row["remote_vtep"])
		if err != nil {
			return nil, err
		}
		entries = append(entries, map[string]any{"mac": mac, "vlanID": ref.VLANID, "vni": ref.VNI, "remoteVTEP": row["remote_vtep"], "hardwareCorrelated": ok})
	}
	remote, err := read.vlanSample(ctx, vxlanRemoteVNITable, ref.VLANID)
	if err != nil {
		return nil, err
	}
	imet := []map[string]any{}
	for _, key := range remote.keys {
		row, err := read.hash(ctx, "APPL_DB", key)
		if err != nil {
			return nil, err
		}
		if row["vni"] == fmt.Sprint(ref.VNI) {
			imet = append(imet, map[string]any{"vni": ref.VNI, "remoteVTEP": strings.TrimPrefix(key, fmt.Sprintf("%s:Vlan%d:", vxlanRemoteVNITable, ref.VLANID)), "source": "APPL_DB"})
		}
	}
	return map[string]any{
		"remoteFDB": entries, "remoteFDBCount": fdb.count, "remoteFDBTruncated": fdb.truncated(),
		"replication": imet, "replicationCount": remote.count, "replicationTruncated": remote.truncated(),
		"forwardingTested": false,
	}, nil
}
