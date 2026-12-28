package browser

import "testing"

func TestSupportedKeyWhitelist(t *testing.T) {
	want := map[string]int{
		"Enter":      13,
		"Backspace":  8,
		"Tab":        9,
		"Escape":     27,
		"ArrowUp":    38,
		"ArrowDown":  40,
		"ArrowLeft":  37,
		"ArrowRight": 39,
		"Home":       36,
		"End":        35,
	}
	if len(keyMappings) != len(want) {
		t.Fatalf("keyMappings has %d entries, want %d", len(keyMappings), len(want))
	}
	for name, vk := range want {
		if !SupportedKey(name) {
			t.Errorf("SupportedKey(%q) = false", name)
			continue
		}
		m, ok := lookupKey(name)
		if !ok {
			t.Errorf("lookupKey(%q) not found", name)
			continue
		}
		if m.Key != name || m.Code != name || m.VirtualKeyCode != vk {
			t.Errorf("lookupKey(%q) = %+v, want key/code %q vk %d", name, m, name, vk)
		}
	}
	for _, name := range []string{"", "a", "F1", "Ctrl+A", "Space", "Delete", "enter", "PageDown"} {
		if SupportedKey(name) {
			t.Errorf("SupportedKey(%q) = true, want false", name)
		}
	}
}

func TestKeyEventParams(t *testing.T) {
	enter, _ := lookupKey("Enter")
	down := keyDownParams(enter)
	if down["type"] != "keyDown" || down["text"] != "\r" || down["unmodifiedText"] != "\r" {
		t.Errorf("Enter keyDown params = %#v", down)
	}
	if down["windowsVirtualKeyCode"] != 13 || down["nativeVirtualKeyCode"] != 13 {
		t.Errorf("Enter virtual key codes = %#v", down)
	}
	up := keyUpParams(enter)
	if up["type"] != "keyUp" {
		t.Errorf("Enter keyUp type = %v", up["type"])
	}
	if _, ok := up["text"]; ok {
		t.Errorf("keyUp must not carry text: %#v", up)
	}

	backspace, _ := lookupKey("Backspace")
	down = keyDownParams(backspace)
	if down["type"] != "rawKeyDown" {
		t.Errorf("Backspace keyDown type = %v, want rawKeyDown", down["type"])
	}
	if _, ok := down["text"]; ok {
		t.Errorf("Backspace keyDown must not carry text: %#v", down)
	}
	if down["windowsVirtualKeyCode"] != 8 {
		t.Errorf("Backspace virtual key = %v", down["windowsVirtualKeyCode"])
	}
}
