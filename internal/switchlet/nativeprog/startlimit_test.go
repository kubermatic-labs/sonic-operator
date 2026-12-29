// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"testing"
	"time"
)

func TestParseTimespan(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"20min": 20 * time.Minute, "1h 30min": 90 * time.Minute, "1.500000s": 1500 * time.Millisecond, "10s": 10 * time.Second,
		"infinity": 0, "0": 0, "": 0, "20 min": 0, "5x": 0, "-1s": 0,
	} {
		got, ok := parseTimespan(in)
		if got != want || ok != (want > 0) {
			t.Errorf("%q: %v %v, want %v", in, got, ok, want)
		}
	}
}
