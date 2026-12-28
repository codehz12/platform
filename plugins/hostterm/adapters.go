package hostterm

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListTimeout = 3 * time.Second
	maxAdapterOutput   = 1 << 20
)

// hostSession is one discovered tmux/screen session. Key and Attached are
// internal routing hints; only public fields are returned to the client.
type hostSession struct {
	Source          string
	Key             string
	Name            string
	Cwd             string
	Cols            int
	Rows            int
	CreatedAtMs     int64
	AttachedClients int
	Attached        bool
	HasCreated      bool
	HasAttached     bool
}

type attachSpec struct {
	path string
	args []string
}

type sourceAdapter interface {
	Source() string
	List(ctx context.Context) ([]hostSession, error)
	AttachSpec(session hostSession) (attachSpec, error)
}

type runFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func resolveAdapters(sources []string, lookPath func(string) (string, error)) []sourceAdapter {
	if len(sources) == 0 {
		sources = []string{"tmux", "screen"}
	}
	seen := make(map[string]bool, len(sources))
	var adapters []sourceAdapter
	for _, source := range sources {
		if seen[source] {
			continue
		}
		seen[source] = true
		switch source {
		case "tmux":
			path, err := lookPath("tmux")
			if err != nil || path == "" {
				continue
			}
			adapters = append(adapters, &tmuxAdapter{bin: path, run: defaultRun})
		case "screen":
			path, err := lookPath("screen")
			if err != nil || path == "" {
				continue
			}
			adapters = append(adapters, &screenAdapter{bin: path, run: defaultRun})
		}
	}
	return adapters
}

// --- tmux --------------------------------------------------------------------

type tmuxAdapter struct {
	bin string
	run runFunc
}

func (*tmuxAdapter) Source() string { return "tmux" }

const tmuxListFormat = "#{session_id}\t#{session_name}\t#{session_width}\t#{session_height}\t#{session_created}\t#{session_attached}"

func (a *tmuxAdapter) List(ctx context.Context) ([]hostSession, error) {
	listCtx, cancel := context.WithTimeout(ctx, defaultListTimeout)
	defer cancel()
	out, err := a.run(listCtx, a.bin, "list-sessions", "-F", tmuxListFormat)
	if err != nil {
		if tmuxNoServer(out) {
			return nil, nil
		}
		return nil, errUnavailable("hostterm: tmux session enumeration failed")
	}
	if len(out) > maxAdapterOutput {
		return nil, errUnavailable("hostterm: tmux list output is too large")
	}
	sessions := make([]hostSession, 0)
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 6)
		if len(fields) < 2 || fields[0] == "" || fields[1] == "" {
			return nil, errUnavailable("hostterm: unexpected tmux list output")
		}
		cols, rows := defaultCols, defaultRows
		if v, ok := parsePositiveInt(fields[2]); ok {
			cols = clampDimension(v)
		}
		if v, ok := parsePositiveInt(fields[3]); ok {
			rows = clampDimension(v)
		}
		s := hostSession{
			Source: "tmux",
			Key:    fields[0],
			Name:   fields[1],
			Cols:   cols,
			Rows:   rows,
		}
		if len(fields) > 4 {
			if sec, ok := parsePositiveInt64(fields[4]); ok {
				s.CreatedAtMs = sec * 1000
				s.HasCreated = true
			}
		}
		if len(fields) > 5 {
			if n, ok := parseNonNegativeInt(fields[5]); ok {
				s.AttachedClients = n
				s.Attached = n > 0
				s.HasAttached = true
			}
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

func (a *tmuxAdapter) AttachSpec(session hostSession) (attachSpec, error) {
	// Session ids are selected only from a just-enumerated list and must have
	// tmux's expected $N form; never pass arbitrary text to the mux client.
	if !tmuxSessionIDPattern.MatchString(session.Key) {
		return attachSpec{}, errSessionNotFound()
	}
	return attachSpec{path: a.bin, args: []string{"attach-session", "-t", session.Key}}, nil
}

var tmuxSessionIDPattern = regexp.MustCompile(`^\$[0-9]+$`)

func tmuxNoServer(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "no server running") ||
		strings.Contains(s, "no sessions") ||
		strings.Contains(s, "failed to connect to server")
}

// --- GNU screen --------------------------------------------------------------

type screenAdapter struct {
	bin string
	run runFunc
}

func (*screenAdapter) Source() string { return "screen" }

const screenListArgs = "-ls"

func (a *screenAdapter) List(ctx context.Context) ([]hostSession, error) {
	listCtx, cancel := context.WithTimeout(ctx, defaultListTimeout)
	defer cancel()
	out, err := a.run(listCtx, a.bin, screenListArgs)
	if err != nil {
		if screenNoSockets(out) {
			return nil, nil
		}
		return nil, errUnavailable("hostterm: screen session enumeration failed")
	}
	if len(out) > maxAdapterOutput {
		return nil, errUnavailable("hostterm: screen list output is too large")
	}
	sessions := make([]hostSession, 0)
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimSuffix(raw, "\r")
		m := screenSessionLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		status := m[3]
		if strings.Contains(strings.ToLower(status), "dead") {
			continue
		}
		attached := strings.Contains(status, "Attached")
		s := hostSession{
			Source:      "screen",
			Key:         m[1] + "." + m[2],
			Name:        m[2],
			Cols:        defaultCols,
			Rows:        defaultRows,
			Attached:    attached,
			HasAttached: true,
		}
		if attached {
			s.AttachedClients = 1
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

var screenSessionLine = regexp.MustCompile(`^\s*([0-9]+)\.(\S+)\s+\((.*)\)\s*$`)
var screenSessionKeyPattern = regexp.MustCompile(`^[0-9]+\.[^\s]+$`)

func (a *screenAdapter) AttachSpec(session hostSession) (attachSpec, error) {
	if !screenSessionKeyPattern.MatchString(session.Key) {
		return attachSpec{}, errSessionNotFound()
	}
	// -x is multi-client attach to an already-attached session; -r is the
	// ordinary detach/reattach path. Both leave the host session running when
	// this client exits. Never use -R/-D/-S: those could create or destroy.
	flag := "-r"
	if session.Attached {
		flag = "-x"
	}
	return attachSpec{path: a.bin, args: []string{flag, session.Key}}, nil
}

func screenNoSockets(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "no sockets found") ||
		strings.Contains(s, "no screen sessions found")
}

// --- helpers -----------------------------------------------------------------

func parsePositiveInt(raw string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 || n > maxDimension {
		return 0, false
	}
	return n, true
}

func parseNonNegativeInt(raw string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parsePositiveInt64(raw string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func clampDimension(n int) int {
	if n < minDimension {
		return defaultCols
	}
	if n > maxDimension {
		return maxDimension
	}
	return n
}

// muxEnv returns the environment for a mux client PTY: inherit the service
// user's environment but clear multiplexer session selectors and force a
// predictable TERM so we don't nest or route to the wrong server.
func muxEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "TERM=") ||
			strings.HasPrefix(kv, "TMUX=") ||
			strings.HasPrefix(kv, "TMUX_PANE=") ||
			strings.HasPrefix(kv, "STY=") ||
			strings.HasPrefix(kv, "SCREEN=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "TERM=xterm-256color")
}
