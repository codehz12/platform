package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"platform/internal/localconsole"
)

const consoleUsageText = `usage: platform console [--plugins]

Starts the temporary host-local 127.0.0.1 admin console and prints a one-time
bootstrap URL. It exits with this command (Ctrl+C), never adds a persistent
platformd listener/route, and never exposes the console through Tailscale/LAN.

options:
  --plugins      initially focus/scroll to the plugin management section
                 (same server, token, cookie, CSRF and /api/admin path)
  --plugins=false do not focus the plugin section (default)
  -h, --help     show this help
`

type consoleOptions struct {
	plugins bool
}

func parseConsoleArgs(args []string) (consoleOptions, bool, error) {
	var opts consoleOptions
	fs := flag.NewFlagSet("platform console", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.plugins, "plugins", false, "initially focus the plugin management section")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, true, nil
		}
		return opts, false, fmt.Errorf("console: %w", err)
	}
	if fs.NArg() != 0 {
		return opts, false, fmt.Errorf("console: unexpected argument %q", fs.Arg(0))
	}
	return opts, false, nil
}

// runConsole starts the temporary loopback admin console and prints its
// one-time bootstrap URL. The console binds 127.0.0.1:0 only, exits with the
// CLI process/context, and never starts a persistent platformd listener.
// --plugins only changes the initial UI section in the bootstrap fragment; all
// plugin operations continue through the existing /api/admin -> admin.sock
// AdminService path.
func runConsole(ctx context.Context, runtimeDir string, args []string, out io.Writer) error {
	if runtimeDir == "" {
		return fmt.Errorf("console: runtime directory is empty")
	}
	opts, help, err := parseConsoleArgs(args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, consoleUsageText)
		return nil
	}
	section := ""
	if opts.plugins {
		section = localconsole.SectionPlugins
	}
	srv, err := localconsole.StartWithOptions(filepath.Join(runtimeDir, "admin.sock"), localconsole.Options{InitialSection: section})
	if err != nil {
		return fmt.Errorf("console: %w", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(cctx)
	}()
	fmt.Fprintf(out, "console URL: %s\n", srv.URL())
	if opts.plugins {
		fmt.Fprintln(out, "initial section: plugins")
	}
	fmt.Fprintln(out, "press Ctrl+C to stop")
	<-ctx.Done()
	return nil
}
