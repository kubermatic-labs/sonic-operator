// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"errors"
	"testing"
)

type authorityJournalBackend struct {
	dir   string
	calls int
	err   error
}

func (b *authorityJournalBackend) ConfigureVLANAuthorityJournal(dir string) error {
	b.dir, b.calls = dir, b.calls+1
	return b.err
}

func TestConfigureVLANAuthorityJournal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		allow, readOnly bool
		dir             string
		backendError    error
		wantError       bool
		calls           int
	}{
		{name: "default needs no journal"},
		{name: "read-only opt-in needs no journal", allow: true, readOnly: true},
		{name: "writes require explicit directory", allow: true, wantError: true},
		{name: "write journal", allow: true, dir: "/journal", calls: 1},
		{name: "configured read-only journal", readOnly: true, dir: "/journal", calls: 1},
		{name: "journal error aborts startup", allow: true, dir: "/journal", backendError: errors.New("directory must be root-only"), wantError: true, calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &authorityJournalBackend{err: tt.backendError}
			err := configureVLANAuthorityJournal(b, tt.dir, tt.allow, tt.readOnly)
			if (err != nil) != tt.wantError || b.calls != tt.calls || (tt.calls > 0 && b.dir != tt.dir) {
				t.Fatalf("error=%v calls=%d dir=%s", err, b.calls, b.dir)
			}
			if tt.backendError != nil && !errors.Is(err, tt.backendError) {
				t.Fatalf("lost backend error: %v", err)
			}
		})
	}
	if err := configureVLANAuthorityJournal(struct{}{}, "/journal", false, true); err == nil {
		t.Fatal("configured unsupported backend")
	}
}
