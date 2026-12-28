// SPDX-License-Identifier: Apache-2.0
package artifact

const ContentDir = "/host/sonic-operator-artifact-content"

func openContent(root string) (*Engine, error) {
	return Open(root, ContentDir, Policy{Baseline: "content-cache"}, func() error { return nil }, func() error { return nil })
}
