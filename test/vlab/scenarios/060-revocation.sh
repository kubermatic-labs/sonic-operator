#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: revocation.
#
# Bump Switch.spec.provisioningGeneration. The old switch identity loses
# access immediately, and a switch identity is denied access to another
# switch's objects.
#
# PLACEHOLDER: skipped until migration step 3 (enrollment and switchlet)
# lands. Replace the skip below with the scenario and keep the file name, so
# the scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "revocation: waits for migration step 3 (enrollment and switchlet)"
