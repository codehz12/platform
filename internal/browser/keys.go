package browser

// keyMapping describes one whitelisted browser key and its CDP dispatch
// parameters. Text is only set for Enter, which generates a char event and
// lets forms submit naturally.
type keyMapping struct {
	Key            string
	Code           string
	VirtualKeyCode int
	Text           string
}

var keyMappings = map[string]keyMapping{
	"Enter":      {Key: "Enter", Code: "Enter", VirtualKeyCode: 13, Text: "\r"},
	"Backspace":  {Key: "Backspace", Code: "Backspace", VirtualKeyCode: 8},
	"Tab":        {Key: "Tab", Code: "Tab", VirtualKeyCode: 9},
	"Escape":     {Key: "Escape", Code: "Escape", VirtualKeyCode: 27},
	"ArrowUp":    {Key: "ArrowUp", Code: "ArrowUp", VirtualKeyCode: 38},
	"ArrowDown":  {Key: "ArrowDown", Code: "ArrowDown", VirtualKeyCode: 40},
	"ArrowLeft":  {Key: "ArrowLeft", Code: "ArrowLeft", VirtualKeyCode: 37},
	"ArrowRight": {Key: "ArrowRight", Code: "ArrowRight", VirtualKeyCode: 39},
	"Home":       {Key: "Home", Code: "Home", VirtualKeyCode: 36},
	"End":        {Key: "End", Code: "End", VirtualKeyCode: 35},
}

func lookupKey(name string) (keyMapping, bool) {
	m, ok := keyMappings[name]
	return m, ok
}

// SupportedKey reports whether key is in the browser.v1 whitelist.
func SupportedKey(key string) bool {
	_, ok := keyMappings[key]
	return ok
}

func keyDownParams(m keyMapping) map[string]any {
	typ := "rawKeyDown"
	params := map[string]any{
		"type":                  typ,
		"key":                   m.Key,
		"code":                  m.Code,
		"windowsVirtualKeyCode": m.VirtualKeyCode,
		"nativeVirtualKeyCode":  m.VirtualKeyCode,
	}
	if m.Text != "" {
		params["type"] = "keyDown"
		params["text"] = m.Text
		params["unmodifiedText"] = m.Text
	}
	return params
}

func keyUpParams(m keyMapping) map[string]any {
	return map[string]any{
		"type":                  "keyUp",
		"key":                   m.Key,
		"code":                  m.Code,
		"windowsVirtualKeyCode": m.VirtualKeyCode,
		"nativeVirtualKeyCode":  m.VirtualKeyCode,
	}
}
