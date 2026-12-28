// Command platform-dshremote-poc is a developer-only Phase 0 read-only probe
// for an already running DSH Web. It does not launch DSH, modify sessions, or
// proxy agent prompts. It is not part of the release set.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"platform/internal/dshremote"
)

const (
	usageText = `platform-dshremote-poc: read-only DSH session/message probe (developer POC)

Usage:
  platform-dshremote-poc --config <path> list [--limit N]
  platform-dshremote-poc --config <path> follow <sessionId> [--max-messages N]

Global flags:
  --config PATH       platform TOML config containing [dsh] attach/secret_file
  --attach URL        loopback DSH origin fallback/override (http://127.0.0.1:3080)
  --secret-file PATH  DSH_HOME/.credentials.yaml fallback/override

Output is compact JSON on stdout; diagnostics go to stderr. This command never
logs secrets, cookies, or raw message content.`
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	_ = getenv
	global := flag.NewFlagSet("platform-dshremote-poc", flag.ContinueOnError)
	global.SetOutput(stderr)
	configPath := global.String("config", "", "platform TOML config containing [dsh] attach/secret_file")
	attachFlag := global.String("attach", "", "loopback DSH origin fallback/override")
	secretFlag := global.String("secret-file", "", "DSH_HOME/.credentials.yaml fallback/override")
	global.Usage = func() { _, _ = io.WriteString(stderr, usageText+"\n") }
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := global.Args()
	if len(rest) == 0 {
		_, _ = io.WriteString(stderr, usageText+"\n")
		return 2
	}
	command := rest[0]
	subArgs := rest[1:]

	switch command {
	case "list":
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", dshremote.DefaultLimit, "maximum number of session summaries")
		fs.Usage = func() {
			_, _ = io.WriteString(stderr, "usage: platform-dshremote-poc --config PATH list [--limit N]\n")
		}
		if err := fs.Parse(subArgs); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() != 0 {
			fail(stderr, errors.New("list takes no positional arguments"))
			return 2
		}
		if *limit < 1 || *limit > dshremote.MaxLimit {
			fail(stderr, fmt.Errorf("--limit must be between 1 and %d", dshremote.MaxLimit))
			return 2
		}
		attach, secret, err := resolveConfig(*configPath, *attachFlag, *secretFlag, getenv)
		if err != nil {
			fail(stderr, err)
			return 2
		}
		client, err := dshremote.New(attach, secret)
		if err != nil {
			fail(stderr, errors.New("cannot initialize DSH remote client"))
			return 1
		}
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		result, err := client.ListSessions(callCtx, *limit)
		if err != nil {
			fail(stderr, err)
			return 1
		}
		if err := writeJSON(stdout, result); err != nil {
			fail(stderr, errors.New("cannot write JSON output"))
			return 1
		}
		return 0
	case "follow":
		sessionID, maxMessages, err := parseFollowArgs(subArgs)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				_, _ = io.WriteString(stderr, "usage: platform-dshremote-poc --config PATH follow <sessionId> [--max-messages N]\n")
				return 0
			}
			fail(stderr, err)
			return 2
		}
		if maxMessages < 1 || maxMessages > dshremote.MaxMaxMessages {
			fail(stderr, fmt.Errorf("--max-messages must be between 1 and %d", dshremote.MaxMaxMessages))
			return 2
		}
		attach, secret, err := resolveConfig(*configPath, *attachFlag, *secretFlag, getenv)
		if err != nil {
			fail(stderr, err)
			return 2
		}
		client, err := dshremote.New(attach, secret)
		if err != nil {
			fail(stderr, errors.New("cannot initialize DSH remote client"))
			return 1
		}
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		result, err := client.FollowSession(callCtx, sessionID, maxMessages)
		if err != nil {
			fail(stderr, err)
			return 1
		}
		if err := writeJSON(stdout, result); err != nil {
			fail(stderr, errors.New("cannot write JSON output"))
			return 1
		}
		return 0
	default:
		fail(stderr, fmt.Errorf("unknown command %q", command))
		return 2
	}
}

// parseFollowArgs accepts the documented positional sessionId followed by
// --max-messages, as well as flags before the positional, because Go's flag
// package alone stops at the first non-flag.
func parseFollowArgs(args []string) (string, int, error) {
	sessionID := ""
	maxMessages := dshremote.DefaultMaxMessages
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help":
			return "", 0, flag.ErrHelp
		case arg == "--max-messages":
			if i+1 >= len(args) {
				return "", 0, errors.New("--max-messages requires a value")
			}
			i++
			value, err := strconv.Atoi(args[i])
			if err != nil {
				return "", 0, errors.New("--max-messages must be an integer")
			}
			maxMessages = value
		case strings.HasPrefix(arg, "--max-messages="):
			value, err := strconv.Atoi(strings.TrimPrefix(arg, "--max-messages="))
			if err != nil {
				return "", 0, errors.New("--max-messages must be an integer")
			}
			maxMessages = value
		case strings.HasPrefix(arg, "-"):
			return "", 0, fmt.Errorf("unknown flag %q", arg)
		default:
			if sessionID != "" {
				return "", 0, errors.New("follow requires exactly one sessionId")
			}
			sessionID = arg
		}
	}
	if sessionID == "" {
		return "", 0, errors.New("follow requires exactly one sessionId")
	}
	return sessionID, maxMessages, nil
}

func resolveConfig(path, attachOverride, secretOverride string, getenv func(string) string) (string, string, error) {
	attach := attachOverride
	secret := secretOverride
	if path != "" {
		var cfg struct {
			DSH struct {
				Attach     string `toml:"attach"`
				SecretFile string `toml:"secret_file"`
			} `toml:"dsh"`
		}
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return "", "", errors.New("cannot load config")
		}
		if attach == "" {
			attach = cfg.DSH.Attach
		}
		if secret == "" {
			secret = cfg.DSH.SecretFile
		}
	}
	if attach == "" || secret == "" {
		return "", "", errors.New("dsh.attach and dsh.secret_file are required (via --config or --attach/--secret-file)")
	}
	return attach, secret, nil
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

func fail(w io.Writer, err error) {
	if err == nil {
		err = errors.New("unknown error")
	}
	_, _ = fmt.Fprintf(w, "platform-dshremote-poc: %v\n", err)
}
