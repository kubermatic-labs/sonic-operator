// SPDX-License-Identifier: Apache-2.0

package client

import (
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
)

// IsSwitchletRefusal reports whether err, also wrapped, is the refusal of a
// state-changing request by an agent that runs as switchlet.
func IsSwitchletRefusal(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), agenterrors.SwitchletRefusalMessage)
}
