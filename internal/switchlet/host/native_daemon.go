// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
)

// Transient native evidence only. It never enters public status or journals.
type daemonEvidence struct {
	PID              int        `json:"pid"`
	BootID           string     `json:"bootID"`
	File             daemonFile `json:"file"`
	Arguments        []string   `json:"arguments"`
	StartUptime      float64    `json:"startUptime"`
	ObservedWall     float64    `json:"observedWall"`
	ObservedUptime   float64    `json:"observedUptime"`
	ConfigModified   float64    `json:"configModified"`
	ConfigChanged    float64    `json:"configChanged"`
	ConfigDigest     string     `json:"configDigest"`
	EnvironmentClean bool       `json:"environmentClean"`
	AuxiliaryClean   bool       `json:"auxiliaryClean"`
	PersistedUsers   []string   `json:"persistedUsers"`
	// StepFile/StepDigest describe chrony's operator-owned makestep drop-in;
	// both are empty when the file is absent or for other daemons.
	StepFile   *daemonFile `json:"stepFile"`
	StepDigest string      `json:"stepDigest"`
}

// Net-SNMP rewrites its persistent USM users right after startup, so a running
// daemon persists exactly its loaded users. A stale or retired name means a
// removed user is still loaded or would be resurrected by the next restart.
func persistedUsersMatch(mode string, q Request, v daemonEvidence) bool {
	want := []string{}
	if mode == "snmp" && q.System != nil && q.System.SNMP != nil {
		for _, u := range q.System.SNMP.Users {
			want = append(want, u.Name)
		}
	}
	slices.Sort(want)
	return slices.Equal(want, slices.Sorted(slices.Values(v.PersistedUsers)))
}

func daemonConfigLoaded(mode string, v daemonEvidence, expected []byte, receipts ...*daemonReceipt) bool {
	if len(receipts) != 1 || receipts[0] == nil {
		return false
	}
	r := receipts[0]
	if r.BootID != v.BootID || r.PID != v.PID || r.StartUptime != v.StartUptime || r.File != v.File {
		return false
	}
	// A drop-in rewritten or removed after activation is not what chronyd loaded.
	if (r.StepFile == nil) != (v.StepFile == nil) || (r.StepFile != nil && *r.StepFile != *v.StepFile) {
		return false
	}
	return daemonProcessMatches(mode, v, expected)
}
func daemonProcessMatches(mode string, v daemonEvidence, expected []byte) bool {
	if !v.EnvironmentClean || !v.AuxiliaryClean || !hashMatches(expected, v.ConfigDigest) || v.StartUptime <= 0 || v.ObservedUptime < v.StartUptime || v.BootID == "" || v.PID <= 0 || v.File.Inode == 0 {
		return false
	}
	args := slices.Clone(v.Arguments)
	switch mode {
	case "snmp":
		// Net-SNMP tokenizes its comma-separated -I argument in place; /proc
		// consequently exposes either one argument or multiple NUL-separated
		// fragments. Normalize only this known native argument.
		start, end := slices.Index(args, "-I"), slices.Index(args, "-p")
		if start < 0 || end <= start+1 {
			return false
		}
		args = append(append(slices.Clone(args[:start+1]), strings.Join(args[start+1:end], ",")), args[end:]...)
		return slices.Equal(args, []string{"/usr/sbin/snmpd", "-f", "-LS0-2d", "-u", "Debian-snmp", "-g", "Debian-snmp", "-I", "-smux,mteTrigger,mteTriggerConf,ifTable,ifXTable,inetCidrRouteTable,ipCidrRouteTable,ip,disk_hw", "-p", "/run/snmpd.pid"})
	case "ntpsec":
		return slices.Equal(args, []string{"/usr/sbin/ntpd", "-p", "/run/ntpd.pid", "-c", "/etc/ntpsec/ntp.conf", "-x", "-N", "-u", "ntpsec:ntpsec"})
	case "chrony":
		return slices.Equal(args, []string{"/usr/sbin/chronyd", "-F", "1"})
	default:
		return false
	}
}
func (n *Native) daemonEvidence(ctx context.Context, mode string) (daemonEvidence, error) {
	data, err := n.run(ctx, "python3", "-c", nativeDaemonProbe, mode)
	if err != nil {
		return daemonEvidence{}, err
	}
	var evidence daemonEvidence
	if json.Unmarshal(data, &evidence) != nil {
		return evidence, ErrNative
	}
	return evidence, nil
}

// daemonLoaded reports whether the running daemon loaded expected: its
// activation receipt names this very process and this very configuration
// file, and the file holds expected.
//
// The receipt's owner and target must be those of q. Its revision may be an
// earlier one when settled, which means that every file of the setting is as
// q declares it: the revision changes with each change of the object, also
// of one that changes no setting (its management policy), and what the
// daemon runs is proven by the process, the file and the content, not by
// the revision (#253). Files that differ still need the exact revision, so
// that the setting is applied, which writes them.
func (n *Native) daemonLoaded(ctx context.Context, mode string, expected []byte, q Request, p NativeProfile, settled bool) bool {
	evidence, err := n.daemonEvidence(ctx, mode)
	if err != nil {
		return false
	}
	r, err := n.readDaemonReceipt(mode)
	if err != nil || !ownerMatches(&r.Claim, q) || (r.Claim.Revision != q.Revision && !settled) || r.Profile != profileIdentity(p) {
		return false
	}
	return daemonConfigLoaded(mode, evidence, expected, r) && persistedUsersMatch(mode, q, evidence) && chronyStepLoaded(mode, q, evidence)
}
