#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: enrollment from first boot.
#
# Boot a switch with only a join token from generated ZTP. It enrolls, gets
# its per-switch client certificate and converges by watching its own
# SwitchConfig. A second redemption of the token raises EnrollmentConflict,
# and a captured ZTP script cannot authenticate after first boot.
#
# PLACEHOLDER: skipped until migration step 3 (enrollment and switchlet)
# lands. Replace the skip below with the scenario and keep the file name, so
# the scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "enrollment from first boot: waits for migration step 3 (enrollment and switchlet)"
