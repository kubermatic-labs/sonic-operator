#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: switchlet and watchdog upgrade.
#
# Roll out new switchlet and watchdog artifacts. Each upgrades A/B with
# confirm-or-rollback, the watchdog separately from the switchlet, and a bad
# artifact rolls back while its batch pauses.
#
# PLACEHOLDER: skipped until the switchlet and watchdog ship as artifacts.
# Replace the skip below with the scenario and keep the file name, so the
# scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "switchlet and watchdog upgrade: waits for the switchlet and watchdog artifacts"
