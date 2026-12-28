package main

import (
	"strings"
	"testing"
)

func TestParseConsoleArgs(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantPlugins bool
		wantHelp    bool
		wantErr     bool
	}{
		{name: "default", args: nil},
		{name: "plugins", args: []string{"--plugins"}, wantPlugins: true},
		{name: "plugins true", args: []string{"--plugins=true"}, wantPlugins: true},
		{name: "plugins false", args: []string{"--plugins=false"}},
		{name: "help", args: []string{"--help"}, wantHelp: true},
		{name: "unknown flag", args: []string{"--bogus"}, wantErr: true},
		{name: "positional", args: []string{"extra"}, wantErr: true},
		{name: "plugins extra", args: []string{"--plugins", "extra"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts, help, err := parseConsoleArgs(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseConsoleArgs(%v) err = %v, wantErr %v", tc.args, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if opts.plugins != tc.wantPlugins || help != tc.wantHelp {
				t.Fatalf("parseConsoleArgs(%v) = plugins:%v help:%v, want plugins:%v help:%v", tc.args, opts.plugins, help, tc.wantPlugins, tc.wantHelp)
			}
		})
	}
}

func TestConsoleUsageMentionsPluginsFlag(t *testing.T) {
	if !strings.Contains(consoleUsageText, "platform console [--plugins]") || !strings.Contains(consoleUsageText, "--plugins=false") {
		t.Fatalf("console usage missing flag semantics:\n%s", consoleUsageText)
	}
}
