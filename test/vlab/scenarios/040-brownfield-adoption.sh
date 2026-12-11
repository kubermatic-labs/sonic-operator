#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: brownfield adoption with foreign config.
#
# Seed CONFIG_DB with configuration the operator does not own, then adopt the
# switch. Owned keys converge, observed and foreign keys are left untouched,
# and shared keys change only in their owned fields.
#
# PLACEHOLDER: skipped until migration step 2 (ownership set) lands. Replace
# the skip below with the scenario and keep the file name, so the scenario
# keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "brownfield adoption with foreign config: waits for migration step 2 (ownership set)"
