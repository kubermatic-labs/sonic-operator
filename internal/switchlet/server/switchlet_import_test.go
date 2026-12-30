// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet/sonic"
)

type importingBackend struct {
	*sonic.SonicBackend
	report *switchcommand.ImportReport
	err    error
}

func (b *importingBackend) ImportConfig(_ context.Context, read func()) (*switchcommand.ImportReport, error) {
	if read != nil {
		read()
	}
	return b.report, b.err
}

// The Import command needs no write ceiling, writes its report whole, or
// compressed, or refuses with the flag to raise. It never cuts a report.
func TestImportCommand(t *testing.T) {
	backend := &importingBackend{report: &switchcommand.ImportReport{}}
	c := newSwitchletCommander(&proxyServer{SwitchBackend: backend}, ceiling.Ceiling{})
	run := func(limit int) (string, error) {
		out := &switchcommand.LimitedBuffer{Limit: limit}
		err := c.Run(t.Context(), api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandImport}, out)
		return out.String(), err
	}
	for n := range 500 {
		backend.report.Objects = append(backend.report.Objects, switchcommand.ImportObject{Kind: "VRF", Spec: json.RawMessage(fmt.Sprintf(`{"name":"Vrf%d"}`, n))})
	}
	for _, limit := range []int{1 << 20, 8 << 10} {
		out, err := run(limit)
		if err != nil || len(out) > limit {
			t.Fatalf("limit %d: %d bytes, %v", limit, len(out), err)
		}
		got, err := switchcommand.DecodeImport(out)
		if err != nil || len(got.Objects) != 500 || string(got.Objects[499].Spec) != `{"name":"Vrf499"}` {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
	out, err := run(100)
	if !errors.Is(err, switchcommand.ErrImportTooLarge) || !strings.Contains(err.Error(), "--switchlet-command-output-bytes") || out != "" {
		t.Fatalf("a report that does not fit: %q, %v", out, err)
	}
	read := false
	if err := c.Import(t.Context(), func() { read = true }, &switchcommand.LimitedBuffer{Limit: 1 << 20}); err != nil || !read {
		t.Fatalf("read passed on: %t, %v", read, err)
	}
	backend.err = errors.New("no snapshot")
	if out, err := run(1 << 20); err == nil || out != "" {
		t.Fatalf("a snapshot that fails: %q, %v", out, err)
	}
	c = newSwitchletCommander(&proxyServer{}, ceiling.Ceiling{})
	if err := c.Run(t.Context(), api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandImport}, io.Discard); !errors.Is(err, switchcommand.ErrNotSupported) {
		t.Fatalf("without a backend: %v", err)
	}
}
