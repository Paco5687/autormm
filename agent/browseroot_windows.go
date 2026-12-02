//go:build windows

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// defaultBrowseDir is where the file browser opens when the viewer has not
// asked for a path.
//
// On Windows the agent that serves a file session is usually the elevated
// LocalSystem helper, whose own home is C:\Windows\system32\config\systemprofile
// — a directory nobody opens this panel to look at, and the reason the browser
// used to land in system32. What a technician wants is the signed-in person's
// files, so ask Windows who is at the console and open their profile instead.
//
// Order of preference:
//  1. the profile of the user in the active console session,
//  2. the profile of a user in any other session (an RDP user, or one who is
//     signed in but disconnected — still the last person to log in),
//  3. our own home, when it is a real user profile (the tray agent's case),
//  4. the profiles directory (C:\Users), to pick a user by hand.
func defaultBrowseDir() (string, error) {
	if dir := consoleUserProfile(); dir != "" {
		return dir, nil
	}
	if dir := anySessionUserProfile(); dir != "" {
		return dir, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && !isServiceProfile(home) {
		return home, nil
	}
	if dir := profilesDir(); dir != "" {
		return dir, nil
	}
	// Nothing resolved: better to say so than to list system32 again.
	return "", fmt.Errorf("no user profile to browse on this host")
}

// consoleUserProfile returns the profile directory of whoever is signed in at
// the physical console, or "" if nobody is (or if we lack the privilege to ask,
// which is the case when we are not running as SYSTEM).
func consoleUserProfile() string {
	sid := windows.WTSGetActiveConsoleSessionId()
	if sid == invalidSession {
		return ""
	}
	return sessionUserProfile(sid)
}

// anySessionUserProfile scans the host's sessions for one with a signed-in user,
// preferring an attached one over a disconnected one.
func anySessionUserProfile() string {
	var info *windows.WTS_SESSION_INFO
	var count uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &info, &count); err != nil {
		return ""
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info)))

	sessions := unsafe.Slice(info, count)
	// Two passes so an active session always wins over a disconnected one.
	for _, want := range []uint32{windows.WTSActive, windows.WTSDisconnected} {
		for _, s := range sessions {
			if s.State != want || s.SessionID == 0 {
				continue
			}
			if dir := sessionUserProfile(s.SessionID); dir != "" {
				return dir
			}
		}
	}
	return ""
}

// sessionUserProfile resolves the profile directory of the user signed into one
// session. An empty result means no user, no privilege, or no such profile on
// disk — all of which simply move us to the next fallback.
func sessionUserProfile(session uint32) string {
	var tok windows.Token
	if err := windows.WTSQueryUserToken(session, &tok); err != nil {
		return ""
	}
	defer tok.Close()
	dir, err := tok.GetUserProfileDirectory()
	if err != nil || dir == "" || isServiceProfile(dir) {
		return ""
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return ""
	}
	return dir
}

// isServiceProfile reports whether a profile path is one of the built-in
// service accounts' (SYSTEM, LOCAL SERVICE, NETWORK SERVICE), which all live
// under the Windows directory rather than in the profiles directory.
func isServiceProfile(dir string) bool {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// profilesDir returns the directory user profiles live in — C:\Users on a
// default install, but it is relocatable, so read where Windows put it.
func profilesDir() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		if dir, _, err := k.GetStringValue("ProfilesDirectory"); err == nil {
			if expanded, err := registry.ExpandString(dir); err == nil {
				dir = expanded
			}
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return dir
			}
		}
	}
	drive := os.Getenv("SystemDrive")
	if drive == "" {
		drive = "C:"
	}
	fallback := drive + `\Users`
	if st, err := os.Stat(fallback); err == nil && st.IsDir() {
		return fallback
	}
	return ""
}
