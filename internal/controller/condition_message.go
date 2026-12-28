// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
)

// truncateMessage keeps condition messages within the API limit.
func truncateMessage(m string) string {
	const limit = 2048
	if len(m) > limit {
		return m[:limit-3] + "..."
	}
	return m
}

func summarizeIDs(ids []string) string {
	const shown = 5
	if len(ids) <= shown {
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(ids[:shown], ", "), len(ids)-shown)
}
