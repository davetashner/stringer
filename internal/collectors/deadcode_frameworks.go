// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bufio"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// svelteKitRouteExports maps SvelteKit route module stems to the export names
// SvelteKit imports from each specific module type.
var svelteKitRouteExports = map[string]map[string]bool{
	"+page": {
		"load": true, "entries": true, "prerender": true,
		"ssr": true, "csr": true, "trailingSlash": true, "config": true,
	},
	"+page.server": {
		"load": true, "actions": true, "entries": true, "prerender": true,
		"ssr": true, "csr": true, "trailingSlash": true, "config": true,
	},
	"+layout": {
		"load": true, "prerender": true,
		"ssr": true, "csr": true, "trailingSlash": true, "config": true,
	},
	"+layout.server": {
		"load": true, "prerender": true,
		"ssr": true, "csr": true, "trailingSlash": true, "config": true,
	},
	"+server": {
		"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true,
		"HEAD": true, "OPTIONS": true, "fallback": true,
		"entries": true, "prerender": true, "trailingSlash": true, "config": true,
	},
}

// svelteKitHookExports maps SvelteKit hooks module stems to the export names
// SvelteKit imports from each hooks entry file.
var svelteKitHookExports = map[string]map[string]bool{
	"hooks.server": {
		"handle": true, "handleFetch": true, "handleError": true,
		"handleValidationError": true, "init": true,
	},
	"hooks.client": {
		"handleError": true, "init": true,
	},
	"hooks": {
		"reroute": true, "transport": true,
	},
}

// svelteKitConfigFiles are config filenames that identify a SvelteKit project root.
var svelteKitConfigFiles = []string{
	"svelte.config.js", "svelte.config.ts", "svelte.config.mjs", "svelte.config.cjs",
}

// svelteKitModuleStem returns the filename without its .js or .ts extension.
func svelteKitModuleStem(base string) (string, bool) {
	switch {
	case strings.HasSuffix(base, ".ts"):
		return strings.TrimSuffix(base, ".ts"), true
	case strings.HasSuffix(base, ".js"):
		return strings.TrimSuffix(base, ".js"), true
	default:
		return "", false
	}
}

// isSvelteKitExport reports whether line exports a name that SvelteKit
// itself imports from relPath. Route modules (+page, +layout, +server) use
// unambiguous filenames; hooks modules (hooks, hooks.server, hooks.client)
// require inSvelteKitHooks to confirm SvelteKit project context and location.
func isSvelteKitExport(name, line, relPath string, inSvelteKitHooks bool) bool {
	if !strings.HasPrefix(strings.TrimSpace(line), "export ") {
		return false
	}
	stem, ok := svelteKitModuleStem(filepath.Base(relPath))
	if !ok {
		return false
	}
	if exports, isRoute := svelteKitRouteExports[stem]; isRoute {
		return exports[name]
	}
	if exports, isHook := svelteKitHookExports[stem]; isHook {
		return inSvelteKitHooks && exports[name]
	}
	return false
}

// isSvelteKitHooksPath reports whether relPath is a SvelteKit hooks entry file
// (<projectRoot>/src/hooks*.{js,ts} or <projectRoot>/hooks*.{js,ts}) belonging
// to a directory with SvelteKit project context (svelte.config.* or a
// package.json referencing @sveltejs/kit).
func isSvelteKitHooksPath(repoPath, relPath string, cache map[string]bool) bool {
	stem, ok := svelteKitModuleStem(filepath.Base(relPath))
	if !ok || svelteKitHookExports[stem] == nil {
		return false
	}
	rel := path.Clean(filepath.ToSlash(relPath))
	dir := path.Dir(rel)
	var candidate string
	switch {
	case dir == "." || dir == "":
		candidate = repoPath
	case path.Base(dir) == "src":
		parent := path.Dir(dir)
		if parent == "." {
			candidate = repoPath
		} else {
			candidate = filepath.Join(repoPath, filepath.FromSlash(parent))
		}
	default:
		candidate = filepath.Join(repoPath, filepath.FromSlash(dir))
	}
	return isSvelteKitProjectDir(repoPath, candidate, cache)
}

func isSvelteKitProjectDir(repoRoot, dir string, cache map[string]bool) bool {
	if cached, ok := cache[dir]; ok {
		return cached
	}
	found := false
	for _, name := range svelteKitConfigFiles {
		if resolved, ok := resolveWithinRepo(filepath.Join(dir, name), repoRoot); ok {
			if isRegularFile(resolved) {
				found = true
				break
			}
		}
	}
	if !found {
		if resolved, ok := resolveWithinRepo(filepath.Join(dir, "package.json"), repoRoot); ok {
			if pkg, err := readBoundedFile(resolved, maxSvelteFileBytes); err == nil {
				found = strings.Contains(pkg, `"@sveltejs/kit"`)
			}
		}
	}
	cache[dir] = found
	return found
}

// resolveWithinRepo resolves symlinks for path and repoRoot and returns the
// canonical path only when it resolves inside repoRoot. Any resolution error
// or symlink target escaping repoRoot returns ("", false).
func resolveWithinRepo(path, repoRoot string) (string, bool) {
	absRoot, err := FS.Abs(repoRoot)
	if err != nil {
		return "", false
	}
	realRoot, err := FS.EvalSymlinks(absRoot)
	if err != nil {
		return "", false
	}
	absPath, err := FS.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := FS.EvalSymlinks(absPath)
	if err != nil {
		return "", false
	}
	realRoot = filepath.Clean(realRoot)
	resolved = filepath.Clean(resolved)
	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolved, true
}

// deadCodeOnlySpecs holds function patterns for languages that only the
// deadcode collector understands; langSpecs would also opt them into
// complexity scoring.
var deadCodeOnlySpecs = map[string]*langSpec{
	".gd": {
		extensions: []string{".gd"},
		funcStart:  regexp.MustCompile(`^\s*(?:@\w+(?:\([^)]*\))?\s+)*(?:static\s+)?func\s+(\w+)\s*\(`),
		endMode:    endDedent,
	},
}

// deadCodeSpec returns the function pattern for ext, or nil.
func deadCodeSpec(ext string) *langSpec {
	if spec := extToSpec[ext]; spec != nil {
		return spec
	}
	return deadCodeOnlySpecs[ext]
}

// godotGDScriptVirtuals are the exact snake_case engine callbacks Godot 4
// invokes on GDScript classes.
var godotGDScriptVirtuals = makeStringSet(`
	_init _static_init _ready _process _physics_process _enter_tree _exit_tree
	_input _unhandled_input _unhandled_key_input _shortcut_input _gui_input _input_event
	_draw _notification _to_string _integrate_forces
	_get _set _get_property_list _validate_property _property_can_revert _property_get_revert
	_get_configuration_warnings _get_minimum_size _has_point _make_custom_tooltip _get_tooltip
	_get_drag_data _can_drop_data _drop_data _structured_text_parser
	_mouse_enter _mouse_exit _mouse_shape_enter _mouse_shape_exit _pressed _toggled
	_initialize _finalize _run _build _process_custom_fx
	_enable_plugin _disable_plugin _handles _edit _make_visible _has_main_screen
	_get_plugin_name _get_plugin_icon _apply_changes _save_external_data
	_use_tile_data_runtime_update _tile_data_runtime_update
	_log_message _log_error _get_focused_accessibility_element`)

// godotCSharpVirtuals are the exact PascalCase engine callbacks Godot 4
// invokes on C# scripts (constructors and ToString are handled by C# itself).
var godotCSharpVirtuals = makeStringSet(`
	_Ready _Process _PhysicsProcess _EnterTree _ExitTree
	_Input _UnhandledInput _UnhandledKeyInput _ShortcutInput _GuiInput _InputEvent
	_Draw _Notification _IntegrateForces
	_Get _Set _GetPropertyList _ValidateProperty _PropertyCanRevert _PropertyGetRevert
	_GetConfigurationWarnings _GetMinimumSize _HasPoint _MakeCustomTooltip _GetTooltip
	_GetDragData _CanDropData _DropData _StructuredTextParser
	_MouseEnter _MouseExit _MouseShapeEnter _MouseShapeExit _Pressed _Toggled
	_Initialize _Finalize _Run _Build _ProcessCustomFx
	_EnablePlugin _DisablePlugin _Handles _Edit _MakeVisible _HasMainScreen
	_GetPluginName _GetPluginIcon _ApplyChanges _SaveExternalData
	_UseTileDataRuntimeUpdate _TileDataRuntimeUpdate
	_LogMessage _LogError _GetFocusedAccessibilityElement`)

func makeStringSet(fields string) map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Fields(fields) {
		set[name] = true
	}
	return set
}

// csharpOverride matches the `override` modifier as a whole word.
var csharpOverride = regexp.MustCompile(`\boverride\b`)

// isGodotVirtual reports whether a GDScript or Godot C# method is an engine
// callback. Godot requires exact callback names per language, and C# callbacks
// must be overrides.
func isGodotVirtual(name, line, ext string) bool {
	switch ext {
	case ".gd":
		return godotGDScriptVirtuals[name]
	case ".cs":
		return godotCSharpVirtuals[name] && csharpOverride.MatchString(stripStringsAndComments(line, ".cs"))
	default:
		return false
	}
}

// isGodotProjectPath reports whether relPath lies inside a directory tree
// containing a project.godot file within repoPath.
func isGodotProjectPath(repoPath, relPath string, cache map[string]bool) bool {
	rel := path.Clean(filepath.ToSlash(relPath))
	dir := path.Dir(rel)
	for {
		var candidate string
		if dir == "." || dir == "" || dir == "/" {
			candidate = repoPath
		} else {
			candidate = filepath.Join(repoPath, filepath.FromSlash(dir))
		}
		if hasGodotProjectFile(repoPath, candidate, cache) {
			return true
		}
		if dir == "." || dir == "" || dir == "/" {
			return false
		}
		next := path.Dir(dir)
		if next == dir {
			return false
		}
		dir = next
	}
}

func hasGodotProjectFile(repoRoot, dir string, cache map[string]bool) bool {
	if cached, ok := cache[dir]; ok {
		return cached
	}
	found := false
	if resolved, ok := resolveWithinRepo(filepath.Join(dir, "project.godot"), repoRoot); ok {
		if isRegularFile(resolved) {
			found = true
		}
	}
	cache[dir] = found
	return found
}

// isGodotAddon reports whether relPath is a script under a Godot `addons/`
// directory, where installed plugins live. Like vendored code they only
// count as references.
func isGodotAddon(relPath string) bool {
	rel := filepath.ToSlash(relPath)
	return strings.HasSuffix(rel, ".gd") && strings.Contains("/"+rel, "/addons/")
}

// godotSceneRef captures the symbols a scene, resource or project file uses
// by name: the receiver of a signal connection
// (`[connection signal="pressed" from="B" to="." method="_on_b"]`), the
// keys of an animation call-method track (`"method": &"explode"`), and C#
// scripts attached by path, whose class shares the file name
// (`path="res://logic/Wall.cs"`).
var godotSceneRef = regexp.MustCompile(
	`(?m)^\[connection\b[^\n]*?\smethod="(\w+)"|"method":\s*&?"(\w+)"|"\*?res://(?:[^"\n]*/)?(\w+)\.cs"`)

// Resource bounds for reference-only files (.svelte, .tscn, .tres, .godot).
// Defined as vars so unit tests can exercise the limits without writing
// multi-megabyte fixtures to disk.
var (
	// maxSvelteFileBytes caps how much of a single .svelte file is read and
	// retained in memory for reference indexing.
	maxSvelteFileBytes int64 = 1 << 20 // 1 MiB

	// maxGodotScanBytes caps total bytes streamed from a single Godot scene,
	// resource, or project file so gigantic embedded assets cannot stall or
	// exhaust memory.
	maxGodotScanBytes int64 = 16 << 20 // 16 MiB

	// maxGodotRefBytes caps the extracted reference text retained per Godot
	// file so adversarial scenes with many distinct matches stay bounded.
	maxGodotRefBytes = 256 << 10 // 256 KiB

	// godotReadBufSize is the fixed streaming buffer size used when scanning
	// Godot text resources line-by-line.
	godotReadBufSize = 64 << 10 // 64 KiB
)

// isReferenceOnlyExt reports whether ext is a scene, resource, or component
// file that defines no symbols itself but contributes symbol references.
func isReferenceOnlyExt(ext string) bool {
	switch ext {
	case ".tscn", ".tres", ".godot", ".svelte":
		return true
	default:
		return false
	}
}

// readReferenceOnlyContent reads a reference-only file with bounded memory
// and returns the text to index: the unique methods and C# scripts named by a
// Godot scene, resource, or project, or a size-bounded Svelte component.
func readReferenceOnlyContent(path, ext string) (string, error) {
	if ext == ".svelte" {
		return readSvelteRefs(path)
	}
	return readGodotRefs(path)
}

func readSvelteRefs(path string) (string, error) {
	return readBoundedFile(path, maxSvelteFileBytes)
}

func readBoundedFile(path string, limit int64) (string, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck // read-only file

	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func readGodotRefs(path string) (string, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck // read-only file

	return extractGodotRefs(io.LimitReader(f, maxGodotScanBytes))
}

// extractGodotRefs streams a Godot scene, resource, or project file line by
// line using a fixed-size buffer. Oversized lines (such as multi-megabyte
// embedded resource blobs) are drained without buffering them in memory.
func extractGodotRefs(r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, godotReadBufSize)
	var sb strings.Builder
	seen := make(map[string]struct{})

	for {
		line, isPrefix, err := br.ReadLine()
		if len(line) > 0 && appendGodotLineRefs(line, &sb, seen) {
			return sb.String(), nil
		}
		for isPrefix && err == nil {
			_, isPrefix, err = br.ReadLine()
		}
		if err == io.EOF {
			return sb.String(), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// appendGodotLineRefs extracts unique symbol references from one Godot line
// into sb, returning true when maxGodotRefBytes is reached.
func appendGodotLineRefs(line []byte, sb *strings.Builder, seen map[string]struct{}) bool {
	for _, m := range godotSceneRef.FindAllSubmatch(line, -1) {
		name := firstCapture(m[1], m[2], m[3])
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		if sb.Len()+len(name)+1 > maxGodotRefBytes {
			return true
		}
		seen[name] = struct{}{}
		sb.WriteString(name)
		sb.WriteByte('\n')
	}
	return false
}

func firstCapture(groups ...[]byte) string {
	for _, g := range groups {
		if len(g) > 0 {
			return string(g)
		}
	}
	return ""
}
