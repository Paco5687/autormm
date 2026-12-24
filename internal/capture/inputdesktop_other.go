//go:build !windows

package capture

import "time"

// FollowInputDesktop is a Windows-only concept: elsewhere there is no separate
// secure desktop to follow, so capture and input always target the session the
// agent already runs in.
func FollowInputDesktop() {}

func onInputDesktop(fn func()) bool   { fn(); return true }
func onCaptureDesktop(fn func()) bool { fn(); return true }
func onCursorDesktop(fn func()) bool  { fn(); return true }

func onCaptureDesktopWithin(fn func(), _ time.Duration) bool { fn(); return true }

func captureStage(string) {}
