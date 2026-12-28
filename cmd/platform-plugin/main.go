// Command platform-plugin is a developer-only authoring/publishing helper for
// trusted static plugin repositories. It is not shipped in the platform
// release set. It creates Ed25519 repository keys, packs plugin source trees
// into deterministic .tar.gz packages and builds/signs repository indexes.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"platform/internal/pluginmgr"
)

const usageText = `usage: platform-plugin <command> [options]

Developer authoring/publishing tool for signed static plugin repositories.
It is not included in the platform release set.

commands:
  keygen --out DIR
      Generate an Ed25519 repository keypair: repo.key (base64 seed, 0600) and
      repo.pub (base64 public key, 0644), then print the public key.

  pack --source DIR --out FILE.tgz
      Validate DIR/manifest.json (manifest v1), bin/** and client/** and write
      a deterministic .tar.gz package. Prints plugin id, version, sha256, size.

  index --packages DIR --repo-id ID --key PRIVATE_KEY_FILE
        [--out DIR] [--base-url URL] [--expires-days N]
        [--generated-at RFC3339]
      Scan *.tgz packages, validate each archive/manifest, build a schema-1
      index.json and Ed25519 signature index.json.sig. Package URLs are
      relative filenames unless --base-url (HTTPS directory) is supplied.

Run "platform-plugin <command> -h" for command options.
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "platform-plugin:", err)
		os.Exit(1)
	}
}

func run(args []string, out, errOut io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usageText)
		if len(args) == 0 {
			return errors.New("a command is required")
		}
		return nil
	}
	switch args[0] {
	case "keygen":
		return runKeygen(args[1:], out, errOut)
	case "pack":
		return runPack(args[1:], out, errOut)
	case "index":
		return runIndex(args[1:], out, errOut)
	default:
		return fmt.Errorf("unknown command %q (see platform-plugin --help)", args[0])
	}
}

func newFlagSet(name string, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string, usage string) (bool, error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return false, err
	}
	if fs.NArg() != 0 {
		return false, fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), usage)
	}
	return false, nil
}

func runKeygen(args []string, out, errOut io.Writer) error {
	fs := newFlagSet("keygen", errOut)
	dir := fs.String("out", "", "output directory")
	help, err := parseFlags(fs, args, "usage: platform-plugin keygen --out DIR")
	if err != nil {
		return err
	}
	if help {
		return nil
	}
	if strings.TrimSpace(*dir) == "" {
		return errors.New("usage: platform-plugin keygen --out DIR")
	}
	outDir := filepath.Clean(*dir)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fmt.Errorf("create key directory: %w", err)
	}
	if info, err := os.Lstat(outDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("key output is not a directory: %s", outDir)
	}
	keyPath := filepath.Join(outDir, "repo.key")
	pubPath := filepath.Join(outDir, "repo.pub")
	for _, p := range []string{keyPath, pubPath} {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("refusing to overwrite existing key file: %s", p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect key path %s: %w", p, err)
		}
	}
	pub, priv, err := pluginmgr.GenerateKeypair()
	if err != nil {
		return err
	}
	privText, err := pluginmgr.EncodePrivateKey(priv)
	if err != nil {
		return err
	}
	pubText, err := pluginmgr.EncodePublicKey(pub)
	if err != nil {
		return err
	}
	if err := writeNewFile(keyPath, []byte(privText+"\n"), 0o600); err != nil {
		return fmt.Errorf("write private key: %w", err)
	}
	if err := writeNewFile(pubPath, []byte(pubText+"\n"), 0o644); err != nil {
		_ = os.Remove(keyPath)
		return fmt.Errorf("write public key: %w", err)
	}
	fmt.Fprintf(out, "wrote private key: %s\n", keyPath)
	fmt.Fprintf(out, "wrote public key: %s\n", pubPath)
	fmt.Fprintf(out, "public key: %s\n", pubText)
	return nil
}

func runPack(args []string, out, errOut io.Writer) error {
	fs := newFlagSet("pack", errOut)
	source := fs.String("source", "", "plugin source directory")
	outFile := fs.String("out", "", "output .tgz path")
	help, err := parseFlags(fs, args, "usage: platform-plugin pack --source DIR --out FILE.tgz")
	if err != nil {
		return err
	}
	if help {
		return nil
	}
	if strings.TrimSpace(*source) == "" || strings.TrimSpace(*outFile) == "" {
		return errors.New("usage: platform-plugin pack --source DIR --out FILE.tgz")
	}
	target := filepath.Clean(*outFile)
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create package output directory: %w", err)
	}
	tmp, err := os.CreateTemp(parent, ".platform-plugin-pack-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary package: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("prepare temporary package: %w", err)
	}
	summary, err := pluginmgr.PackPluginDir(*source, tmp)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("flush temporary package: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary package: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("set package mode: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("install package: %w", err)
	}
	cleanup = false
	fmt.Fprintf(out, "package: %s\n", target)
	fmt.Fprintf(out, "pluginId: %s\n", summary.PluginID)
	fmt.Fprintf(out, "version: %s\n", summary.Version)
	fmt.Fprintf(out, "sha256: %s\n", summary.SHA256)
	fmt.Fprintf(out, "size: %d\n", summary.Size)
	return nil
}

func runIndex(args []string, out, errOut io.Writer) error {
	fs := newFlagSet("index", errOut)
	packages := fs.String("packages", "", "directory containing *.tgz packages")
	repoID := fs.String("repo-id", "", "repository id")
	keyFile := fs.String("key", "", "Ed25519 private key file (hex/base64 seed)")
	outDir := fs.String("out", "", "output directory (default: packages directory)")
	baseURL := fs.String("base-url", "", "optional HTTPS package URL prefix")
	expiresDays := fs.Int("expires-days", 30, "index validity in days")
	generatedAt := fs.String("generated-at", "", "RFC3339 generation time (default: now)")
	help, err := parseFlags(fs, args, "usage: platform-plugin index --packages DIR --repo-id ID --key PRIVATE_KEY_FILE")
	if err != nil {
		return err
	}
	if help {
		return nil
	}
	if strings.TrimSpace(*packages) == "" || strings.TrimSpace(*repoID) == "" || strings.TrimSpace(*keyFile) == "" {
		return errors.New("usage: platform-plugin index --packages DIR --repo-id ID --key PRIVATE_KEY_FILE")
	}
	if *expiresDays < 1 {
		return errors.New("--expires-days must be at least 1")
	}
	keyData, err := readSmallFile(*keyFile, 16<<10)
	if err != nil {
		return fmt.Errorf("read private key: %w", err)
	}
	priv, err := pluginmgr.ParsePrivateKey(string(keyData))
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}
	opts := pluginmgr.IndexOptions{BaseURL: *baseURL, ExpiresDays: *expiresDays}
	if strings.TrimSpace(*generatedAt) != "" {
		parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(*generatedAt))
		if perr != nil {
			return fmt.Errorf("--generated-at must be RFC3339: %w", perr)
		}
		opts.GeneratedAt = parsed
	}
	raw, err := pluginmgr.BuildIndexFromPackages(*packages, *repoID, opts)
	if err != nil {
		return err
	}
	sig, err := pluginmgr.SignIndex(raw, priv)
	if err != nil {
		return err
	}
	dir := *outDir
	if strings.TrimSpace(dir) == "" {
		dir = *packages
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create index output directory: %w", err)
	}
	indexPath := filepath.Join(dir, "index.json")
	sigPath := filepath.Join(dir, "index.json.sig")
	if err := writePairAtomic(indexPath, raw, sigPath, sig, 0o644); err != nil {
		return err
	}
	var meta struct {
		RepoID      string `json:"repoId"`
		GeneratedAt string `json:"generatedAt"`
		ExpiresAt   string `json:"expiresAt"`
		Plugins     []struct {
			Versions []json.RawMessage `json:"versions"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return fmt.Errorf("decode generated index: %w", err)
	}
	versions := 0
	for _, p := range meta.Plugins {
		versions += len(p.Versions)
	}
	sum := sha256.Sum256(raw)
	fmt.Fprintf(out, "index: %s\n", indexPath)
	fmt.Fprintf(out, "signature: %s\n", sigPath)
	fmt.Fprintf(out, "repoId: %s\n", meta.RepoID)
	fmt.Fprintf(out, "generatedAt: %s\n", meta.GeneratedAt)
	fmt.Fprintf(out, "expiresAt: %s\n", meta.ExpiresAt)
	fmt.Fprintf(out, "plugins: %d\n", len(meta.Plugins))
	fmt.Fprintf(out, "versions: %d\n", versions)
	fmt.Fprintf(out, "sha256: %s\n", hex.EncodeToString(sum[:]))
	return nil
}

func writeNewFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func readSmallFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() < 0 || info.Size() > maxBytes {
		return nil, errors.New("file is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("file is too large")
	}
	return data, nil
}

func writePairAtomic(firstPath string, first []byte, secondPath string, second []byte, mode os.FileMode) error {
	firstOld, firstExists, err := readIfExists(firstPath)
	if err != nil {
		return err
	}
	secondOld, secondExists, err := readIfExists(secondPath)
	if err != nil {
		return err
	}
	dir := filepath.Dir(firstPath)
	t1, err := writeTempFile(dir, first, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(t1) }()
	t2, err := writeTempFile(dir, second, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(t2) }()
	restore := func() {
		restoreOne(firstPath, firstOld, firstExists)
		restoreOne(secondPath, secondOld, secondExists)
	}
	if err := os.Rename(t1, firstPath); err != nil {
		return fmt.Errorf("install index: %w", err)
	}
	if err := os.Rename(t2, secondPath); err != nil {
		restore()
		return fmt.Errorf("install signature: %w", err)
	}
	return nil
}

func readIfExists(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("inspect existing %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("existing %s is not a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read existing %s: %w", path, err)
	}
	return data, true, nil
}

func restoreOne(path string, data []byte, existed bool) {
	if existed {
		_ = os.WriteFile(path, data, 0o644)
		return
	}
	_ = os.Remove(path)
}

func writeTempFile(dir string, data []byte, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, ".platform-plugin-index-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary index file: %w", err)
	}
	name := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("write temporary index file: %w", err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("prepare temporary index file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("flush temporary index file: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close temporary index file: %w", err)
	}
	cleanup = false
	return name, nil
}
