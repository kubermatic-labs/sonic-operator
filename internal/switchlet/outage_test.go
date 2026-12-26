// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Only a request kube-apiserver processed is an answer: a refusal is one, an
// overloaded or failing server and a broken connection are not.
func TestAnswered(t *testing.T) {
	r := schema.GroupResource{Group: "sonic.k8c.io", Resource: "switchconfigs"}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{apierrors.NewUnauthorized("x"), true},
		{apierrors.NewForbidden(r, "leaf1", errors.New("x")), true},
		{fmt.Errorf("wrapped: %w", apierrors.NewNotFound(r, "leaf1")), true},
		{apierrors.NewTooManyRequests("x", 1), false},
		{apierrors.NewInternalError(errors.New("etcd")), false},
		{apierrors.NewServiceUnavailable("x"), false},
		{apierrors.NewGenericServerResponse(502, "get", r, "leaf1", "bad gateway", 0, true), false},
		{errors.New("connection refused"), false},
	} {
		if got := answered(tc.err); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}
