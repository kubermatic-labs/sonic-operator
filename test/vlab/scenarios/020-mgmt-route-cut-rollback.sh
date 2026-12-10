#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: management-route cut with rollback.
#
# Apply a generation that cuts the switch's management route. The switch rolls
# back to the previous generation within the watchdog deadline, reports the
# failure in status, and does not retry that generation until it changes.
#
# PLACEHOLDER: skipped until migration step 2 (transaction engine) lands.
# Replace the skip below with the scenario and keep the file name, so the
# scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "management-route cut with rollback: waits for migration step 2 (transaction engine)"
