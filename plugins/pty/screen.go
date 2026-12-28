package pty

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/vt"
)

// terminalScreen is the optional P1b VT screen model for one managed PTY.
//
// It is deliberately bounded (visible screen only; no scrollback) and is not
// an authority for terminal state: all output still streams to the client as
// raw pty.output bytes. Its only job is to serialize the current visible
// screen+cursor for an attach that explicitly asks for restore:"snapshot".
// All methods must be called with instance.outMu held.
type terminalScreen struct {
	emu *vt.Emulator
}

func newTerminalScreen(cols, rows int) *terminalScreen {
	e := vt.NewEmulator(cols, rows)
	e.SetScrollbackSize(0)
	return &terminalScreen{emu: e}
}

func (s *terminalScreen) write(chunk []byte) {
	if s == nil || s.emu == nil || len(chunk) == 0 {
		return
	}
	_, _ = s.emu.Write(chunk)
}

func (s *terminalScreen) resize(cols, rows int) {
	if s == nil || s.emu == nil {
		return
	}
	s.emu.Resize(cols, rows)
}

// snapshot returns an xterm-compatible repaint of the current visible screen
// and cursor. It never includes scrollback and returns ok=false when no screen
// exists or the encoded frame would exceed maxBytes (caller falls back to the
// P0 reset frame). Caller must hold instance.outMu and no blocking I/O here.
func (s *terminalScreen) snapshot(maxBytes int) ([]byte, bool) {
	if s == nil || s.emu == nil || maxBytes <= 0 {
		return nil, false
	}
	// Bound the work performed for adversarial huge screens; fall back to the
	// reset frame instead of building an enormous temporary string.
	if s.emu.Width()*s.emu.Height() > 250_000 {
		return nil, false
	}
	var b strings.Builder
	// The client clears/resets its local surface before applying a snapshot.
	// Explicitly leave alternate-screen mode when inactive and enter it when
	// the PTY is currently displaying the alternate screen.
	if s.emu.IsAltScreen() {
		b.WriteString("\x1b[?1049h")
	} else {
		b.WriteString("\x1b[?1049l")
	}
	b.WriteString("\x1b[2J\x1b[H")
	rendered := s.emu.Render()
	if rendered != "" {
		// Render uses '\n' between rows; make each row start at column 0.
		b.WriteString(strings.ReplaceAll(rendered, "\n", "\r\n"))
	}
	// Reset attributes, restore cursor position/visibility, and never emit a
	// trailing newline that could scroll the freshly painted screen.
	b.WriteString("\x1b[0m")
	pos := s.emu.CursorPosition()
	if pos.X < 0 {
		pos.X = 0
	}
	if pos.Y < 0 {
		pos.Y = 0
	}
	fmt.Fprintf(&b, "\x1b[%d;%dH", pos.Y+1, pos.X+1)
	if s.emu.CursorHidden() {
		b.WriteString("\x1b[?25l")
	} else {
		b.WriteString("\x1b[?25h")
	}
	if b.Len() > maxBytes {
		return nil, false
	}
	return []byte(b.String()), true
}
