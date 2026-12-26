//go:build !linux && !darwin

package sandbox

import "testing"

func testMain(m *testing.M) int { return m.Run() }
