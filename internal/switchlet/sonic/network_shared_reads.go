// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"sync"
)

// sharedReads holds what the FRR and consumer checks read from the bgp and
// swss containers, so that entries checked right after each other do not run
// the same commands again.
type sharedReads struct {
	// identity limits the sharing to what the image of a container fixes.
	identity bool
	mu       sync.Mutex
	out      map[string][]byte
}

type sharedReadsKey struct{}

// WithSharedReads lets the network entries handled under the returned context
// share their read-only container commands: FRR's running configuration and
// summary, the supervisor states and the identity of the EVPN consumers. It
// is for one look at many entries, and for writes of which none depends on
// what FRR made of an earlier one. A preflight that fails and is repeated
// reads anew. Session states and relay processes are never shared.
func WithSharedReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedReadsKey{}, &sharedReads{out: map[string][]byte{}})
}

// WithSharedIdentity shares only the identity of the EVPN consumers: the
// hashes and the version that the images of the containers fix. It is for
// all writes of a generation, also those that depend on each other.
func WithSharedIdentity(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedReadsKey{}, &sharedReads{identity: true, out: map[string][]byte{}})
}

// sharedIdentity is sharedRead for a command whose result the image of a
// container fixes.
func sharedIdentity(ctx context.Context, name string, read func() ([]byte, error)) ([]byte, error) {
	s, _ := ctx.Value(sharedReadsKey{}).(*sharedReads)
	return s.do(name, read)
}

// sharedRead returns the shared result of the command name, or runs read and
// shares its result. An error is not shared.
func sharedRead(ctx context.Context, name string, read func() ([]byte, error)) ([]byte, error) {
	s, _ := ctx.Value(sharedReadsKey{}).(*sharedReads)
	if s == nil || s.identity {
		return read()
	}
	return s.do(name, read)
}

func (s *sharedReads) do(name string, read func() ([]byte, error)) ([]byte, error) {
	if s == nil {
		return read()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if out, ok := s.out[name]; ok {
		return out, nil
	}
	out, err := read()
	if err == nil {
		s.out[name] = out
	}
	return out, err
}

func forgetSharedReads(ctx context.Context) {
	if s, _ := ctx.Value(sharedReadsKey{}).(*sharedReads); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		clear(s.out)
	}
}
