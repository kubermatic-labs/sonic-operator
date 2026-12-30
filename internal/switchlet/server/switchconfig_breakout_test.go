// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	swerrors "github.com/kubermatic-labs/sonic-operator/internal/switchlet/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/internal/switchlet/switchletpb"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/txn"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

const (
	whole = "1x100G"
	split = "4x25G"
)

// layoutBackend is ownBackend with parent ports. A changed layout is saved
// with the network group.
type layoutBackend struct {
	*ownBackend
	modes map[string]string
	// broken are ports that are not those of the mode BREAKOUT_CFG has.
	broken map[string]bool
	// unread are ports whose layout cannot be read.
	unread map[string]bool
	// applyErr and verifyErr are the results of the breakout's own steps.
	applyErr, verifyErr error
	breakouts, verified int
	snapshots           int
	planned             []swtypes.PortBreakoutRequest
	// restoreErr stops the rollback.
	restoreErr error
}

func (b *layoutBackend) ChangedPortBreakouts(_ context.Context, requests []swtypes.PortBreakoutRequest) ([]string, error) {
	var out []string
	for _, r := range requests {
		if b.modes[r.Port] != r.Mode {
			out = append(out, r.Port)
		}
	}
	return out, nil
}

func (b *layoutBackend) ObservePortBreakout(_ context.Context, r swtypes.PortBreakoutRequest) (*swtypes.NetworkResult, error) {
	if b.unread[r.Port] {
		return nil, errors.New("redis is loading")
	}
	ok := b.modes[r.Port] == r.Mode && !b.broken[r.Port]
	out := &swtypes.NetworkResult{Exists: true, ConfigurationVerified: ok, RuntimeVerified: ok, PersistenceVerified: ok}
	if !ok {
		out.Message = "PORT|" + r.Port + " is not of the mode"
	}
	return out, nil
}

func (b *layoutBackend) ApplyPortBreakout(ctx context.Context) error {
	b.breakouts++
	if err := b.guard(ctx); err != nil || b.applyErr != nil {
		return errors.Join(err, b.applyErr)
	}
	b.modes[b.planned[0].Port] = b.planned[0].Mode
	return nil
}

func (b *layoutBackend) VerifyPortBreakout(context.Context) error {
	b.verified++
	return b.verifyErr
}

type layoutGroup struct{ b *layoutBackend }

func (g layoutGroup) Name() string                  { return sonic.BreakoutTableGroup }
func (g layoutGroup) Deadline() time.Duration       { return 150 * time.Second }
func (g layoutGroup) Persist(context.Context) error { return nil }
func (g layoutGroup) Snapshot(ctx context.Context) ([]byte, error) {
	g.b.snapshots++
	if len(g.b.planned) == 0 {
		return nil, errors.New("no breakout planned")
	}
	return json.Marshal(g.b.modes)
}

func (g layoutGroup) Restore(_ context.Context, data []byte) error {
	if g.b.restoreErr != nil {
		return g.b.restoreErr
	}
	g.b.modes = nil
	return json.Unmarshal(data, &g.b.modes)
}

// layoutServer is a server whose switch has applied the claims.
func layoutServer(t *testing.T, claims ...string) (*proxyServer, *layoutBackend, *txClock) {
	t.Helper()
	s, own, clock, path := ownServer(t)
	b := &layoutBackend{ownBackend: own, modes: map[string]string{"Ethernet0": whole, "Ethernet4": whole}, broken: map[string]bool{}, unread: map[string]bool{}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e, err := txn.Open(dir, []txn.Group{txGroup{own.txBackend}, layoutGroup{b}}, txn.Options{Clock: clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.guard = e.Guard
	s.SwitchBackend, s.transactions = b, e
	for _, claim := range claims {
		_, owner, _ := strings.Cut(claim, "/")
		b.applied[owner] = true
	}
	if err := (&ownershipStore{path: path}).save(&ownershipRecord{Version: ownershipRecordVersion, Claims: claims}); err != nil {
		t.Fatal(err)
	}
	return s, b, clock
}

// layoutRequest is ownedRequest with breakouts, "Ethernet0=4x25G" each.
func layoutRequest(t *testing.T, b *layoutBackend, generation int64, breakouts []string, claims ...string) *pb.ApplySwitchConfigRequest {
	t.Helper()
	var entries []string
	for _, claim := range claims {
		_, owner, _ := strings.Cut(claim, "/")
		entries = append(entries, owner)
	}
	out := ownedRequest(generation, claims, entries...)
	b.planned = nil
	for _, s := range breakouts {
		port, mode, _ := strings.Cut(s, "=")
		r := swtypes.PortBreakoutRequest{Port: port, Mode: mode, ChildAdminState: "down"}
		if b.modes[port] != mode {
			b.planned = append(b.planned, r)
		}
		spec, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		out.Entries = append(out.Entries, &pb.SwitchConfigEntry{Source: "Breakout/" + port, Network: &pb.NetworkRequest{Kind: swtypes.KindBreakout, OwnerId: port, SpecJson: spec}})
	}
	return out
}

func TestSwitchConfigBreakout(t *testing.T) {
	s, b, _ := layoutServer(t, "VRF/a")
	first, confirmed := apply(t, s, layoutRequest(t, b, 2, []string{"Ethernet0=" + split, "Ethernet4=" + whole}, "VRF/a"))
	if first.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED || confirmed.GetStatus().GetCode() != 0 {
		t.Fatalf("%v, %v", first.GetStatus(), confirmed.GetStatus())
	}
	if b.modes["Ethernet0"] != split || b.breakouts != 1 || len(b.ensured) != 0 {
		t.Fatalf("modes %v, %d breakouts, entries written %v", b.modes, b.breakouts, b.ensured)
	}
	if b.verified != 2 {
		t.Fatalf("the breakout was verified %d times, want after the apply and at the confirmation", b.verified)
	}
	// The next generation has the same breakouts. Its transaction does not
	// have the breakout group.
	if _, confirmed = apply(t, s, layoutRequest(t, b, 3, []string{"Ethernet0=" + split, "Ethernet4=" + whole}, "VRF/a", "VRF/b")); confirmed.GetStatus().GetCode() != 0 {
		t.Fatal(confirmed.GetStatus())
	}
	if b.snapshots != 1 || b.breakouts != 1 || !b.applied["b"] {
		t.Fatalf("%d snapshots, %d breakouts, applied %v", b.snapshots, b.breakouts, b.applied)
	}
	// Without the breakouts, the ports stay.
	if _, confirmed = apply(t, s, layoutRequest(t, b, 4, nil, "VRF/a", "VRF/b")); confirmed.GetStatus().GetCode() != 0 || b.modes["Ethernet0"] != split {
		t.Fatalf("%v, modes %v", confirmed.GetStatus(), b.modes)
	}
}

// The transaction in flight has the breakout group and the deadline of it.
func TestSwitchConfigBreakoutGroups(t *testing.T) {
	s, b, clock := layoutServer(t, "VRF/a")
	request := layoutRequest(t, b, 2, []string{"Ethernet0=" + split}, "VRF/a")
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request); out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	st, err := s.transactions.Status(t.Context())
	if err != nil || !slices.Equal(st.Entry.Groups, []string{sonic.NetworkTableGroup, sonic.BreakoutTableGroup}) || st.Entry.DeadlineUptime != 160 {
		t.Fatalf("%+v %v", st.Entry, err)
	}
	// Another generation waits for it, also one without a change of a port.
	other := layoutRequest(t, b, 3, []string{"Ethernet0=" + split}, "VRF/a")
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), other); out.GetStatus().GetCode() != swerrors.SERVER_ERROR || !strings.Contains(out.GetStatus().GetMessage(), "is not finished") {
		t.Fatal(out.GetStatus())
	}
	clock.mu.Lock()
	clock.sec += 150
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil || b.modes["Ethernet0"] != whole {
		t.Fatal(done, err, b.modes)
	}
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c3"), request)
	if out.GetStatus().GetCode() != swerrors.ROLLED_BACK || b.breakouts != 1 {
		t.Fatalf("%v, %d breakouts", out.GetStatus(), b.breakouts)
	}
}

func TestSwitchConfigBreakoutRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change    func(*proxyServer, *layoutBackend)
		breakouts []string
		claims    []string
		want      []string
	}{
		"adds an object":      {nil, []string{"Ethernet0=" + split}, []string{"VRF/a", "VRF/b", "VRF/c"}, []string{"the breakout of Ethernet0 needs", "it adds VRF/c"}},
		"drops an object":     {nil, []string{"Ethernet0=" + split}, []string{"VRF/a"}, []string{"it drops VRF/b"}},
		"changes an object":   {func(_ *proxyServer, b *layoutBackend) { delete(b.applied, "b") }, []string{"Ethernet0=" + split}, []string{"VRF/a", "VRF/b"}, []string{"the switch does not have VRF/b as requested"}},
		"another port broken": {func(_ *proxyServer, b *layoutBackend) { b.broken["Ethernet4"] = true }, []string{"Ethernet0=" + split, "Ethernet4=" + whole}, []string{"VRF/a", "VRF/b"}, []string{"Breakout/Ethernet4", "PORT|Ethernet4 is not of the mode"}},
		"another port unread": {func(_ *proxyServer, b *layoutBackend) { b.unread["Ethernet4"] = true }, []string{"Ethernet0=" + split, "Ethernet4=" + whole}, []string{"VRF/a", "VRF/b"}, []string{"Breakout/Ethernet4 cannot be read (redis is loading)"}},
		"only a broken port":  {func(_ *proxyServer, b *layoutBackend) { b.broken["Ethernet4"] = true }, []string{"Ethernet4=" + whole}, []string{"VRF/a", "VRF/b", "VRF/c"}, []string{"PORT|Ethernet4 is not of the mode"}},
		"ownership is lost":   {func(s *proxyServer, _ *layoutBackend) { _ = os.Remove(s.ownership.path) }, []string{"Ethernet0=" + split}, []string{"VRF/a", "VRF/b"}, []string{"lost its record of owned configuration"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, b, _ := layoutServer(t, "VRF/a", "VRF/b")
			if tc.change != nil {
				tc.change(s, b)
			}
			applied, modes := maps.Clone(b.applied), maps.Clone(b.modes)
			request := layoutRequest(t, b, 2, tc.breakouts, tc.claims...)
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			if err != nil || out.GetStatus().GetCode() != swerrors.SERVER_ERROR {
				t.Fatal(out.GetStatus(), err)
			}
			for _, want := range append(tc.want, "nothing was changed") {
				if !strings.Contains(out.GetStatus().GetMessage(), want) {
					t.Errorf("%q does not say %q", out.GetStatus().GetMessage(), want)
				}
			}
			if !maps.Equal(applied, b.applied) || !maps.Equal(modes, b.modes) || len(b.ensured) != 0 || b.snapshots != 0 {
				t.Errorf("written: %v %v %v, %d snapshots", b.applied, b.modes, b.ensured, b.snapshots)
			}
			// It is not latched: the same generation goes on once the reason is
			// gone.
			if st, err := s.transactions.Status(t.Context()); err != nil || st.Failed != nil || st.Entry != nil {
				t.Errorf("%+v %v", st, err)
			}
		})
	}
}

func TestSwitchConfigBreakoutFails(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*layoutBackend)
		latched bool
	}{
		"verification": {func(b *layoutBackend) { b.verifyErr = errors.New("port down") }, true},
		"apply":        {func(b *layoutBackend) { b.applyErr = errors.New("a row appeared") }, true},
		"not ready":    {func(b *layoutBackend) { b.applyErr = errors.Join(txn.ErrNotReady, errors.New("busy")) }, false},
		"other entry": {func(b *layoutBackend) {
			reads := 0
			b.daemons = func() (map[string]string, error) {
				if reads++; reads > 1 {
					return map[string]string{"swss.service": "2"}, nil
				}
				return map[string]string{"swss.service": "1"}, nil
			}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, b, _ := layoutServer(t, "VRF/a")
			tc.change(b)
			request := layoutRequest(t, b, 2, []string{"Ethernet0=" + split}, "VRF/a")
			out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			want := uint32(swerrors.ROLLED_BACK)
			if !tc.latched {
				want = swerrors.SERVER_ERROR
			}
			if out.GetStatus().GetCode() != want || b.modes["Ethernet0"] != whole {
				t.Fatalf("%v, modes %v", out.GetStatus(), b.modes)
			}
			if st, err := s.transactions.Status(t.Context()); err != nil || (st.Failed != nil) != tc.latched || st.Entry != nil {
				t.Fatalf("%+v %v", st, err)
			}
			tried := b.breakouts
			_, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			if (b.breakouts > tried) == tc.latched {
				t.Fatalf("latched %v, but tried %d and then %d times", tc.latched, tried, b.breakouts)
			}
			// The reason of the rollback is not hidden by a later refusal.
			delete(b.applied, "a")
			if out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request); tc.latched && out.GetStatus().GetCode() != swerrors.ROLLED_BACK {
				t.Fatal(out.GetStatus())
			}
		})
	}
}

// A rollback that cannot go on is reported with what stops it to every
// generation with breakouts, and each delivery tries it again.
func TestSwitchConfigBreakoutReportsUnfinishedRollback(t *testing.T) {
	for name, breakouts := range map[string][]string{
		"same breakout":   {"Ethernet0=" + split},
		"nothing changes": {"Ethernet4=" + whole},
	} {
		t.Run(name, func(t *testing.T) {
			s, b, _ := layoutServer(t, "VRF/a")
			b.verifyErr = errors.New("port down")
			b.restoreErr = errors.New("VLAN_MEMBER|Vlan1|Ethernet1 is in the way. Remove it")
			_, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), layoutRequest(t, b, 2, []string{"Ethernet0=" + split}, "VRF/a"))
			if st, err := s.transactions.Status(t.Context()); err != nil || st.Entry == nil || st.Entry.Phase != txn.PhaseRollingBack {
				t.Fatalf("%+v %v", st, err)
			}
			next := layoutRequest(t, b, 3, breakouts, "VRF/a")
			out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), next)
			message := out.GetStatus().GetMessage()
			if out.GetStatus().GetCode() != swerrors.SERVER_ERROR || !strings.Contains(message, "previous rollback still incomplete") || !strings.Contains(message, "VLAN_MEMBER|Vlan1|Ethernet1 is in the way. Remove it") {
				t.Fatal(out.GetStatus())
			}
			if strings.Contains(message, "nothing was changed") || b.breakouts != 1 {
				t.Fatalf("%q, %d breakouts", message, b.breakouts)
			}
			// Once nothing stops the rollback, the delivery finishes it and
			// goes on with its own generation.
			b.restoreErr, b.verifyErr = nil, nil
			next = layoutRequest(t, b, 3, breakouts, "VRF/a")
			b.planned = []swtypes.PortBreakoutRequest{{Port: "Ethernet0", Mode: split}}
			out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), next)
			if out.GetStatus().GetCode() != swerrors.CONFIRMATION_REQUIRED {
				t.Fatal(out.GetStatus())
			}
			want, tried := split, 2
			if name == "nothing changes" {
				want, tried = whole, 1
			}
			if b.modes["Ethernet0"] != want || b.breakouts != tried {
				t.Fatalf("modes %v, %d breakouts", b.modes, b.breakouts)
			}
		})
	}
}
