// Copyright 2019-2026 go-sccp authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package main

import "testing"

func TestAddress(t *testing.T) {
	for _, tc := range []struct {
		digits string
		ssn    uint
		valid  bool
	}{
		{"", 254, true},
		{"123456789012345", 6, true},
		{"1234567890123456", 6, false},
		{"123B", 6, false},
		{"", 255, false},
		{"123", 262, false},
	} {
		a, err := address(tc.digits, tc.ssn)
		if (err == nil) != tc.valid {
			t.Errorf("address(%q, %d) = %v, %v", tc.digits, tc.ssn, a, err)
		}
		if err == nil && (uint(a.SSN) != tc.ssn || a.RouteOnSSN != (tc.digits == "")) {
			t.Errorf("address(%q, %d) = %v", tc.digits, tc.ssn, a)
		}
	}
}
