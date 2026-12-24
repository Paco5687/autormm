//go:build windows

package capture

import (
	"log"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// moveLogN counts how many pointer moves have been logged; the first few carry
// the virtual-screen metrics and computed absolute coords so a mis-mapped cursor
// (e.g. pinned to an edge) is diagnosable from the agent log. Guarded by the
// injector mutex that MouseMove already holds.
var moveLogN int

var (
	user32             = syscall.NewLazyDLL("user32.dll")
	procSendInput      = user32.NewProc("SendInput")
	procGetSystemMet   = user32.NewProc("GetSystemMetrics")
	procSetCursorPos   = user32.NewProc("SetCursorPos")
	procMapVirtualKeyW = user32.NewProc("MapVirtualKeyW")
)

// extendedKeys are the keys Windows marks with KEYEVENTF_EXTENDEDKEY. Without
// the flag their scan codes collide with the numeric keypad, so arrows and
// navigation keys arrive as numbers in some applications.
var extendedKeys = map[string]bool{
	"ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true,
	"Insert": true, "Delete": true, "Home": true, "End": true,
	"PageUp": true, "PageDown": true,
	"ControlRight": true, "AltRight": true,
	"NumpadEnter": true, "NumpadDivide": true,
}

const (
	inputMouse    = 0
	inputKeyboard = 1

	smCXScreen = 0
	smCYScreen = 1

	// Virtual-screen metrics (bounding box of all monitors).
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	mouseeventfMove        = 0x0001
	mouseeventfVirtualDesk = 0x4000
	mouseeventfAbsolute    = 0x8000
	mouseeventfLeftDown    = 0x0002
	mouseeventfLeftUp      = 0x0004
	mouseeventfRightDown   = 0x0008
	mouseeventfRightUp     = 0x0010
	mouseeventfMiddleDown  = 0x0020
	mouseeventfMiddleUp    = 0x0040
	mouseeventfWheel       = 0x0800
	mouseeventfHWheel      = 0x1000

	keyeventfExtendedKey = 0x0001
	keyeventfKeyUp       = 0x0002
	keyeventfUnicode     = 0x0004

	// MAPVK_VK_TO_VSC
	mapvkVKToVSC = 0

	wheelDelta = 120
)

// INPUT-sized structures (40 bytes each on amd64), padded so unsafe.Sizeof
// matches the Win32 INPUT union.
type mouseInputEvent struct {
	typ         uint32
	_pad0       uint32
	dx          int32
	dy          int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	_pad1       uint32
	dwExtraInfo uintptr
}

type keyInputEvent struct {
	typ         uint32
	_pad0       uint32
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	_pad1       uint32
	dwExtraInfo uintptr
	_tail       uint64
}

type winInjector struct {
	mu sync.Mutex
}

func newInjector() (Injector, error) { return &winInjector{}, nil }

func systemMetric(i int) int {
	r, _, _ := procGetSystemMet.Call(uintptr(i))
	// GetSystemMetrics returns a 32-bit signed int. Metrics like
	// SM_?VIRTUALSCREEN are negative when a monitor sits left of / above the
	// primary; int(r) zero-extends the DWORD and turns e.g. -2067 into
	// 4294965229, which wrecks the coordinate mapping. Sign-extend via int32.
	return int(int32(r))
}

// SendInput targets the calling thread's desktop, so in console-worker mode
// these must run on the thread following the input desktop — otherwise clicks
// and keystrokes vanish at the lock screen.
func sendMouse(e *mouseInputEvent) {
	e.typ = inputMouse
	onInputDesktop(func() {
		inputStage("SendInput")
		procSendInput.Call(1, uintptr(unsafe.Pointer(e)), unsafe.Sizeof(*e))
	})
}

func sendKey(e *keyInputEvent) {
	e.typ = inputKeyboard
	onInputDesktop(func() {
		inputStage("SendInput")
		procSendInput.Call(1, uintptr(unsafe.Pointer(e)), unsafe.Sizeof(*e))
	})
}

func (in *winInjector) MouseMove(x, y int) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	// SendInput with MOUSEEVENTF_ABSOLUTE|VIRTUALDESK reaches the secure desktop
	// (SetCursorPos does not reliably), but needs the pixels normalised to
	// 0..65535 over the virtual screen. Run the whole thing on the
	// desktop-following thread so the metrics reflect the active desktop.
	onInputDesktop(func() {
		vx := systemMetric(smXVirtualScreen)
		vy := systemMetric(smYVirtualScreen)
		vw := systemMetric(smCXVirtualScreen)
		vh := systemMetric(smCYVirtualScreen)
		dw, dh := vw, vh
		if dw < 2 {
			dw = 2
		}
		if dh < 2 {
			dh = 2
		}
		ax := int32((x - vx) * 65535 / (dw - 1))
		ay := int32((y - vy) * 65535 / (dh - 1))
		e := &mouseInputEvent{dx: ax, dy: ay, dwFlags: mouseeventfMove | mouseeventfAbsolute | mouseeventfVirtualDesk}
		e.typ = inputMouse
		inputStage("SendInput")
		n, _, _ := procSendInput.Call(1, uintptr(unsafe.Pointer(e)), unsafe.Sizeof(*e))
		// Also place the pointer directly. SendInput is what the ordinary desktop
		// honours, but it does not reliably move the pointer on the Winlogon
		// secure desktop (keyboard injection there works, mouse movement does
		// not) — and SetCursorPos covers that case. Both set the same absolute
		// position, so issuing both is idempotent rather than fighting.
		inputStage("SetCursorPos")
		sc, _, _ := procSetCursorPos.Call(uintptr(uint32(int32(x))), uintptr(uint32(int32(y))))
		if moveLogN < 6 { // log the first few moves so a bad mapping is visible
			moveLogN++
			desktop, _ := inputDesktopName()
			log.Printf("input move #%d: src=(%d,%d) vscreen=(x%d y%d w%d h%d) -> abs=(%d,%d) sendinput=%d setcursorpos=%v desktop=%q following=%v",
				moveLogN, x, y, vx, vy, vw, vh, ax, ay, n, sc != 0, desktop, isFollowing())
		}
	})
	return nil
}

func (in *winInjector) MouseButton(button int, down bool) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var flag uint32
	switch button {
	case 0:
		flag = mouseeventfLeftUp
		if down {
			flag = mouseeventfLeftDown
		}
	case 1:
		flag = mouseeventfMiddleUp
		if down {
			flag = mouseeventfMiddleDown
		}
	case 2:
		flag = mouseeventfRightUp
		if down {
			flag = mouseeventfRightDown
		}
	default:
		return nil
	}
	sendMouse(&mouseInputEvent{dwFlags: flag})
	return nil
}

func (in *winInjector) Scroll(dx, dy int) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if dy != 0 {
		// Browser deltaY>0 means scrolling down; Windows wheel-down is negative.
		sendMouse(&mouseInputEvent{mouseData: uint32(int32(-dy * wheelDelta)), dwFlags: mouseeventfWheel})
	}
	if dx != 0 {
		sendMouse(&mouseInputEvent{mouseData: uint32(int32(dx * wheelDelta)), dwFlags: mouseeventfHWheel})
	}
	return nil
}

func (in *winInjector) Key(code string, down bool) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	vk, ok := codeToVK[code]
	if !ok {
		return nil
	}
	var flags uint32
	if !down {
		flags = keyeventfKeyUp
	}
	if extendedKeys[code] {
		flags |= keyeventfExtendedKey
	}
	// Send the scan code alongside the virtual key. Apps that read the keyboard
	// through scan codes rather than VK state — Chromium/Electron ones in
	// particular — otherwise miss injected modifiers, so combinations like
	// Shift+Enter arrive as a bare Enter even though Shift+letter works.
	scan, _, _ := procMapVirtualKeyW.Call(uintptr(vk), mapvkVKToVSC)
	sendKey(&keyInputEvent{wVk: vk, wScan: uint16(scan), dwFlags: flags})
	return nil
}

// TypeText injects Unicode text via KEYEVENTF_UNICODE (scan code = code unit),
// which types any character regardless of keyboard layout — used by the mobile
// on-screen keyboard.
func (in *winInjector) TypeText(text string) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, u16 := range utf16.Encode([]rune(text)) {
		sendKey(&keyInputEvent{wScan: u16, dwFlags: keyeventfUnicode})
		sendKey(&keyInputEvent{wScan: u16, dwFlags: keyeventfUnicode | keyeventfKeyUp})
	}
	return nil
}

func (in *winInjector) Close() error { return nil }

// MouseMoveRel injects motion rather than a position.
//
// MOUSEEVENTF_MOVE without MOUSEEVENTF_ABSOLUTE is what the raw-input path a
// game reads is built on, so this reaches DirectInput and mouse-look the way a
// physical mouse does. No SetCursorPos here: placing the pointer is precisely
// what must not happen when the application is steering it.
func (in *winInjector) MouseMoveRel(dx, dy int) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if dx == 0 && dy == 0 {
		return nil
	}
	onInputDesktop(func() {
		e := &mouseInputEvent{dx: int32(dx), dy: int32(dy), dwFlags: mouseeventfMove}
		e.typ = inputMouse
		inputStage("SendInput")
		procSendInput.Call(1, uintptr(unsafe.Pointer(e)), unsafe.Sizeof(*e))
	})
	return nil
}
