#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: rollback with the agent killed.
#
# Apply a generation that cuts the management route, then kill the agent
# process before it confirms. The independent watchdog rolls the switch back
# within the deadline without the agent.
#
# PLACEHOLDER: skipped until migration step 2 (transaction engine and
# watchdog) lands. Replace the skip below with the scenario and keep the file
# name, so the scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "rollback with the agent killed: waits for migration step 2 (transaction engine and watchdog)"
