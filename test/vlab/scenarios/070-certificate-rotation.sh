#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: certificate rotation.
#
# Shorten the client certificate lifetime so the switchlet renews through a
# CertificateSigningRequest. The switch keeps converging across the rotation
# and its Lease never lapses.
#
# PLACEHOLDER: skipped until migration step 3 (enrollment and switchlet)
# lands. Replace the skip below with the scenario and keep the file name, so
# the scenario keeps its place in the run order.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::skip "certificate rotation: waits for migration step 3 (enrollment and switchlet)"
