package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"platform/internal/adminrpc"
)

// runPlugins provides the local convenience front-end for pluginmgr operations.
// Every mutation still goes through the same admin.sock AdminService and obeys
// role/remote policy; this command is always a local root actor.
func runPlugins(ctx context.Context, client *adminrpc.Client, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: platform plugins <list|available|install|update|enable|disable|remove|rollback|operation> ...")
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("usage: platform plugins list")
		}
		return adminCallAndPrint(ctx, client, "plugins.list", nil, out)
	case "available":
		repo, rest, err := parsePluginFlags(args[1:], map[string]bool{"--repo": true})
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return errors.New("usage: platform plugins available [--repo REPO]")
		}
		var params any
		if repo != "" {
			params = map[string]any{"repoId": repo}
		}
		return adminCallAndPrint(ctx, client, "plugins.available", params, out)
	case "install":
		pluginID, opts, err := pluginCommandArgs(args[1:], map[string]bool{"--repo": true, "--version": true, "--no-enable": false, "--wait": false})
		if err != nil {
			return err
		}
		if pluginID == "" || opts["--repo"] == "" || opts["--version"] == "" {
			return errors.New("usage: platform plugins install <pluginId> --repo REPO --version VERSION [--no-enable] [--wait]")
		}
		params := map[string]any{"repoId": opts["--repo"], "pluginId": pluginID, "version": opts["--version"]}
		if _, ok := opts["--no-enable"]; ok {
			params["enable"] = false
		}
		_, wait := opts["--wait"]
		return pluginMutation(ctx, client, "plugins.install", params, wait, out)
	case "update":
		pluginID, opts, err := pluginCommandArgs(args[1:], map[string]bool{"--repo": true, "--version": true, "--wait": false})
		if err != nil {
			return err
		}
		if pluginID == "" {
			return errors.New("usage: platform plugins update <pluginId> [--version VERSION] [--repo REPO] [--wait]")
		}
		params := map[string]any{"pluginId": pluginID}
		if opts["--version"] != "" {
			params["version"] = opts["--version"]
		}
		if opts["--repo"] != "" {
			params["repoId"] = opts["--repo"]
		}
		_, wait := opts["--wait"]
		return pluginMutation(ctx, client, "plugins.update", params, wait, out)
	case "enable":
		pluginID, opts, err := pluginCommandArgs(args[1:], map[string]bool{"--version": true, "--wait": false})
		if err != nil {
			return err
		}
		if pluginID == "" {
			return errors.New("usage: platform plugins enable <pluginId> [--version VERSION] [--wait]")
		}
		params := map[string]any{"pluginId": pluginID}
		if opts["--version"] != "" {
			params["version"] = opts["--version"]
		}
		_, wait := opts["--wait"]
		return pluginMutation(ctx, client, "plugins.enable", params, wait, out)
	case "disable", "remove":
		pluginID, opts, err := pluginCommandArgs(args[1:], map[string]bool{"--wait": false})
		if err != nil {
			return err
		}
		if pluginID == "" {
			return fmt.Errorf("usage: platform plugins %s <pluginId> [--wait]", args[0])
		}
		_, wait := opts["--wait"]
		return pluginMutation(ctx, client, "plugins."+args[0], map[string]any{"pluginId": pluginID}, wait, out)
	case "rollback":
		pluginID, opts, err := pluginCommandArgs(args[1:], map[string]bool{"--version": true, "--wait": false})
		if err != nil {
			return err
		}
		if pluginID == "" {
			return errors.New("usage: platform plugins rollback <pluginId> [--version VERSION] [--wait]")
		}
		params := map[string]any{"pluginId": pluginID}
		if opts["--version"] != "" {
			params["version"] = opts["--version"]
		}
		_, wait := opts["--wait"]
		return pluginMutation(ctx, client, "plugins.rollback", params, wait, out)
	case "operation":
		if len(args) != 2 || strings.HasPrefix(args[1], "-") {
			return errors.New("usage: platform plugins operation <operationId>")
		}
		return adminCallAndPrint(ctx, client, "plugins.operation", map[string]any{"operationId": args[1]}, out)
	default:
		return fmt.Errorf("unknown plugins subcommand %q", args[0])
	}
}

func pluginCommandArgs(args []string, valueFlags map[string]bool) (string, map[string]string, error) {
	var pluginID string
	opts := map[string]string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			if pluginID != "" {
				return "", nil, fmt.Errorf("unexpected argument %q", arg)
			}
			pluginID = arg
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		wantValue, known := valueFlags[name]
		if !known {
			return "", nil, fmt.Errorf("unknown option %q", name)
		}
		if wantValue {
			if !hasValue {
				if i+1 >= len(args) {
					return "", nil, fmt.Errorf("%s requires a value", name)
				}
				i++
				value = args[i]
			}
			if value == "" {
				return "", nil, fmt.Errorf("%s requires a non-empty value", name)
			}
			opts[name] = value
		} else {
			if hasValue {
				return "", nil, fmt.Errorf("%s does not take a value", name)
			}
			opts[name] = ""
		}
	}
	return pluginID, opts, nil
}

func parsePluginFlags(args []string, valueFlags map[string]bool) (string, []string, error) {
	var repo string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			rest = append(rest, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		if !valueFlags[name] {
			return "", nil, fmt.Errorf("unknown option %q", name)
		}
		if !hasValue {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("%s requires a value", name)
			}
			i++
			value = args[i]
		}
		if name == "--repo" {
			repo = value
		}
	}
	return repo, rest, nil
}

func adminCallAndPrint(ctx context.Context, client *adminrpc.Client, op string, params any, out io.Writer) error {
	raw, err := client.AdminCall(ctx, op, params)
	if err != nil {
		return fmt.Errorf("admin %s: %w", op, err)
	}
	return printPrettyJSON(raw, out)
}

func printPrettyJSON(raw json.RawMessage, out io.Writer) error {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return errors.New("invalid admin response")
	}
	pretty.WriteByte('\n')
	_, _ = out.Write(pretty.Bytes())
	return nil
}

type pluginOperationView struct {
	OperationID  string `json:"operationId"`
	State        string `json:"state"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
	Operation    *struct {
		State        string `json:"state"`
		ErrorCode    string `json:"errorCode"`
		ErrorMessage string `json:"errorMessage"`
	} `json:"operation"`
}

func pluginMutation(ctx context.Context, client *adminrpc.Client, op string, params map[string]any, wait bool, out io.Writer) error {
	raw, err := client.AdminCall(ctx, op, params)
	if err != nil {
		return fmt.Errorf("admin %s: %w", op, err)
	}
	var started pluginOperationView
	if err := json.Unmarshal(raw, &started); err != nil || started.OperationID == "" {
		return errors.New("admin: invalid plugin operation response")
	}
	if !wait {
		return printPrettyJSON(raw, out)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		currentRaw, err := client.AdminCall(ctx, "plugins.operation", map[string]any{"operationId": started.OperationID})
		if err != nil {
			return fmt.Errorf("admin plugins.operation: %w", err)
		}
		var current pluginOperationView
		if err := json.Unmarshal(currentRaw, &current); err != nil || current.Operation == nil {
			return errors.New("admin: invalid plugin operation response")
		}
		state := current.Operation.State
		if state == "succeeded" || state == "failed" {
			if err := printPrettyJSON(currentRaw, out); err != nil {
				return err
			}
			if state == "failed" {
				code := current.Operation.ErrorCode
				message := current.Operation.ErrorMessage
				if code == "" {
					code = "plugin.operation_failed"
				}
				if message == "" {
					message = "plugin operation failed"
				}
				return fmt.Errorf("plugin operation failed: %s: %s", code, message)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("plugin operation %s is still %s", started.OperationID, state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
