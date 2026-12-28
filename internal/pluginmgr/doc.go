// Package pluginmgr implements the P1 plugin manager core: manifest v1
// validation, Ed25519-signed static repository indexes, bounded package
// download/verification, safe tar.gz extraction, the plugin-store catalog and
// serialized asynchronous install/update/enable/disable/remove/rollback
// operations that hand enabled external plugin specs to a Runtime.
//
// # Trust and compatibility
//
// P1 supports only trusted curated plugins from locally configured HTTPS
// repositories. Repository URLs and Ed25519 public keys are local trust
// decisions; remote admin callers may only name a configured repoId, plugin
// id and version. Public keys are 32-byte Ed25519 keys encoded as base64
// (standard or URL-safe, padded or raw) or hex. A package must be a .tar.gz
// containing manifest.json, an executable under bin/ and optionally static
// client/ resources. runtime.type must be process; clientExtension modes are
// limited to declarative and web (webview/native are rejected).
//
// # Runtime and catalog
//
// The catalog lives at <stateDir>/plugin-store/catalog.json
// (schemaVersion 1, 0600), packages at packages/<pluginId>/<version>/ and
// transient downloads at staging/. Builtins are read-only entries supplied by
// the caller and never appear in RuntimeSpec output. Runtime.Reconcile always
// receives the complete set of currently enabled external specs, with
// absolute command/workDir paths inside plugin-store. Init validates the
// catalog and every installed package manifest and fails closed on corruption
// or inconsistency instead of resetting state; it does not call Runtime.
// ReconcileEnabled can be used by platformd after Init.
//
// # Operations
//
// Install, Update, Enable, Disable, Remove and Rollback are asynchronous and
// strictly serialized: a second mutation while one is queued/running returns
// plugin.operation_in_progress. Request-shape/read-only/busy errors are
// returned synchronously (no operation); execution failures are recorded in
// the Operation (state, phase, errorCode, errorMessage) and returned by
// WaitOperation with the same code. Operation snapshots are available through
// Operation and Jobs, and are retained in a bounded history. Close cancels the
// active operation's context and waits for it to finish.
//
// Install with Enable omitted/true refuses an incompatible serverApi with
// plugin.incompatible without storing it; Enable=false allows storing it
// disabled, but Enable later rejects it. Update/Enable/Rollback reject
// incompatible versions, and Update refuses to switch to them even while
// disabled. Any enabled/candidate plugin must declare at least one capability.
// Capability conflicts (including builtin capabilities) use
// plugin.capability_conflict; external ids may not collide with builtins.
//
// # Error codes
//
// In addition to design/plugins/manager.md codes (plugin.not_found,
// plugin.not_installed, plugin.already_installed, plugin.version_not_found,
// plugin.invalid_manifest, plugin.incompatible, plugin.capability_conflict,
// plugin.signature_invalid, plugin.hash_mismatch, plugin.download_failed,
// plugin.operation_in_progress, plugin.operation_not_found, capability.unavailable),
// this implementation uses plugin.invalid_request, plugin.invalid_index,
// plugin.index_expired, plugin.invalid_package, plugin.store_failed and
// plugin.operation_canceled. Messages are caller-safe and never include host
// paths or fetched content.
package pluginmgr
