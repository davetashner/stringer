// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/testable"
)

// assertDead checks which of the named symbols are reported.
func assertDead(t *testing.T, signals []signal.RawSignal, dead, alive []string) {
	t.Helper()
	for _, name := range dead {
		assert.NotNil(t, findSignal(signals, name), "%s should be flagged", name)
	}
	for _, name := range alive {
		assert.Nil(t, findSignal(signals, name), "%s should not be flagged", name)
	}
}

func TestDeadCode_JSObjectLiteralMethods(t *testing.T) {
	code := `const t = initTRPC.create({
  errorFormatter({ shape }) {
    return shape;
  },
});

client.subscribe(undefined, {
  onData(data) {
    switch (data.kind) {
      case 'a': {
        break;
      }
    }
  },
  async onStarted() {
    log("it's {unbalanced");
  },
  nested: {
    onNested() {
    },
  },
});

export default {
  redirects() {
    return { rewrite() {
      },
      fromReturn() {
      },
    };
  },
};

export class Service {
  private opts = {
    onOption() {
    },
  };

  neverCalledMethod(a: string) {
    return a;
  }
}

function neverCalledFunction() {
}
`
	for _, file := range []string{"src/app.ts", "src/app.tsx", "src/app.js"} {
		t.Run(file, func(t *testing.T) {
			signals := writeDeadCodeFixture(t, map[string]string{
				"package.json": `{"private": true}`, file: code,
			}, signal.CollectorOpts{})
			assertDead(t, signals,
				[]string{"neverCalledMethod", "neverCalledFunction"},
				[]string{"errorFormatter", "onData", "onStarted", "onNested", "redirects", "fromReturn", "onOption"})
		})
	}
}

func TestScanJSObjectLines(t *testing.T) {
	// Each source marks the line under test with "HERE".
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{"call argument", "f({\nHERE() {", true},
		{"second argument", "f(a, {\nHERE() {", true},
		{"array element", "x = [{\nHERE() {", true},
		{"arrow returning object", "const f = () => ({\nHERE() {", true},
		{"logical operand", "x = a && {\nHERE() {", true},
		{"JSX attribute", "<A opts={{\nHERE() {", true},
		{"after regexp with brace", "f({ re: /[/{]'\"/,\nHERE() {", true},
		{"after template literal", "f({ s: `a{${b({c: 1})}{`,\nHERE() {", true},
		{"after comments", "f({ // it's {\n/* {\n{ */\nHERE() {", true},
		{"after JSX apostrophe", "f({ a: <p>Don't {x} </p>,\nHERE() {", true},
		{"after division", "f({ a: b / c, d: e / g,\nHERE() {", true},
		{"after escaped quote", `f({ a: 'it\'s {',` + "\nHERE() {", true},
		{"after sibling method", "f({ a() { return {}; },\nHERE() {", true},
		{"value named default", "f({ default: {\nHERE() {", true},
		{"ternary after member case access", "function f(req) { const c = req.case; return ok ? null : {\nHERE() {", true},
		{"double quote after word", "f({ a: return\"}\",\nHERE() {", true},

		{"class", "class A {\nHERE() {", false},
		{"TS void return type", "function f(): void {\nHERE() {", false},
		{"class method TS void return", "class A { init(): void {\nHERE() {", false},
		{"class extends", "class A extends B {\nHERE() {", false},
		{"class expression in object", "f({ a: class {\nHERE() {", false},
		{"arrow body", "f(() => {\nHERE() {", false},
		{"function body", "f(function () {\nHERE() {", false},
		{"method body in object", "f({ a() {\nHERE() {", false},
		{"case block", "switch (a) { case b: {\nHERE() {", false},
		{"default block", "switch (a) { default: {\nHERE() {", false},
		{"nested block", "if (a) { {\nHERE() {", false},
		{"closed object", "f({ a: 1 });\nHERE() {", false},
		{"template text", "f({ a: `\nHERE() {", false},
		{"block comment", "f({ /*\nHERE() {", false},
		{"unbalanced close", "}}\nHERE() {", false},
		{"top level", "\nHERE() {", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := strings.Split(tt.src, "\n")
			got := scanJSObjectLines(tt.src, len(lines))
			require.Len(t, got, len(lines))
			assert.Equal(t, tt.want, got[len(lines)-1])
		})
	}
}

func TestDeadCode_SvelteKitExports(t *testing.T) {
	signals := writeDeadCodeFixture(t, map[string]string{
		"svelte.config.js": "export default {};\n",
		"src/routes/+page.ts": `export async function load() {
}
export function entries() {
}
export function strayExport() {
}
`,
		"src/routes/+layout.server.js": "function csr() {\n}\n",
		"src/routes/api/+server.ts": `export async function GET() {
}
export const POST = async () => {
};
export function fallback() {
}
`,
		"src/hooks.server.ts": "export async function handle() {\n}\n",
		"src/hooks.client.ts": "export function handleError() {\n}\n",
		"src/hooks.ts":        "export function reroute() {\n}\n",
		"src/lib/other.ts":    "export function PATCH() {\n}\nexport function fromComponent() {\n}\n",
		"src/routes/+page.svelte": `<script>
  import { fromComponent } from '$lib/other';
</script>
`,
	}, signal.CollectorOpts{})
	assertDead(t, signals,
		[]string{"strayExport", "csr", "PATCH"}, // not a convention, not exported, not a route file
		[]string{"load", "entries", "GET", "POST", "fallback", "handle", "handleError", "reroute", "fromComponent"})
}

func TestDeadCode_SvelteKitMismatchedExports(t *testing.T) {
	// Each convention name appears only once in the fixture, in a module where
	// SvelteKit does not recognize it, so deadcode must report every one.
	signals := writeDeadCodeFixture(t, map[string]string{
		"svelte.config.js": "export default {};\n",
		"src/routes/+page.ts": `export function DELETE() {
}
export function actions() {
}
`,
		"src/routes/+layout.ts": `export function entries() {
}
export function PUT() {
}
`,
		"src/routes/api/+server.ts": `export function load() {
}
`,
		"src/hooks.server.ts": `export function reroute() {
}
export function HEAD() {
}
`,
		"src/hooks.client.ts": `export function handleFetch() {
}
`,
		"src/hooks.ts": `export function handleValidationError() {
}
export function OPTIONS() {
}
`,
		"src/lib/hooks.ts": `export function transport() {
}
export function handle() {
}
`,
	}, signal.CollectorOpts{})
	assertDead(t, signals,
		[]string{
			"DELETE", "actions",
			"entries", "PUT",
			"load",
			"reroute", "HEAD",
			"handleFetch",
			"handleValidationError", "OPTIONS",
			"transport", "handle",
		},
		nil)
}

func TestDeadCode_SvelteKitHooksContext(t *testing.T) {
	t.Run("non-SvelteKit project flags hooks exports", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"package.json": `{"private": true}`,
			"src/lib/hooks.ts": `export function load() {
}
export function GET() {
}
export function handle() {
}
export function reroute() {
}
`,
			"src/hooks.ts": `export function transport() {
}
`,
			"src/hooks.server.ts": `export function handleFetch() {
}
`,
			"src/hooks.client.ts": `export function handleError() {
}
`,
		}, signal.CollectorOpts{})
		assertDead(t, signals,
			[]string{"load", "GET", "handle", "reroute", "transport", "handleFetch", "handleError"},
			nil)
	})

	t.Run("package.json @sveltejs/kit establishes context for hooks entrypoints only", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"package.json": `{"private": true, "devDependencies": {"@sveltejs/kit": "^2.0.0"}}`,
			"src/hooks.server.ts": `export async function handle() {
}
`,
			"src/lib/hooks.ts": `export function reroute() {
}
`,
		}, signal.CollectorOpts{})
		assertDead(t, signals, []string{"reroute"}, []string{"handle"})
	})

	t.Run("monorepo scopes hooks context to SvelteKit subproject", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"package.json":              `{"private": true}`,
			"apps/web/svelte.config.js": "export default {};\n",
			"apps/web/src/hooks.server.ts": `export async function handle() {
}
`,
			"packages/core/src/hooks.server.ts": `export async function handleFetch() {
}
`,
			"packages/core/src/hooks.ts": `export function reroute() {
}
`,
		}, signal.CollectorOpts{})
		assertDead(t, signals, []string{"handleFetch", "reroute"}, []string{"handle"})
	})

	t.Run("rejects symlinked package.json and svelte.config escaping scan root", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsidePkg := filepath.Join(outsideDir, "package.json")
		outsideCfg := filepath.Join(outsideDir, "svelte.config.js")
		require.NoError(t, os.WriteFile(outsidePkg, []byte(`{"devDependencies": {"@sveltejs/kit": "^2.0.0"}}`), 0o600))
		require.NoError(t, os.WriteFile(outsideCfg, []byte("export default {};\n"), 0o600))

		repoDir := t.TempDir()
		writeFile := func(rel, content string) {
			full := filepath.Join(repoDir, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
			require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
		}
		writeFile("package.json", `{"private": true}`)
		writeFile("nested-pkg/src/hooks.ts", "export function reroute() {\n}\n")
		writeFile("nested-cfg/src/hooks.server.ts", "export async function handle() {\n}\n")
		writeFile("shared/package.json", `{"devDependencies": {"@sveltejs/kit": "^2.0.0"}}`)
		writeFile("nested-inrepo/src/hooks.client.ts", "export function handleError() {\n}\n")

		require.NoError(t, os.Symlink(outsidePkg, filepath.Join(repoDir, "nested-pkg", "package.json")))
		require.NoError(t, os.Symlink(outsideCfg, filepath.Join(repoDir, "nested-cfg", "svelte.config.js")))
		require.NoError(t, os.Symlink(filepath.Join("..", "shared", "package.json"), filepath.Join(repoDir, "nested-inrepo", "package.json")))

		realOutsidePkg, err := filepath.EvalSymlinks(outsidePkg)
		require.NoError(t, err)

		origFS := FS
		t.Cleanup(func() { FS = origFS })
		openedOutside := false
		FS = &testable.MockFileSystem{
			OpenFn: func(name string) (*os.File, error) {
				if resolved, evalErr := filepath.EvalSymlinks(name); evalErr == nil && resolved == realOutsidePkg {
					openedOutside = true
				}
				return origFS.Open(name)
			},
		}

		c := &DeadCodeCollector{}
		signals, err := c.Collect(context.Background(), repoDir, signal.CollectorOpts{})
		require.NoError(t, err)
		assert.False(t, openedOutside, "package.json symlink escaping scan root must not be opened")
		assertDead(t, signals, []string{"reroute", "handle"}, []string{"handleError"})
	})
}

func TestIsSvelteKitExport(t *testing.T) {
	allowed := map[string][]string{
		"+page.ts":          {"load", "entries", "prerender", "ssr", "csr", "trailingSlash", "config"},
		"+page.server.js":   {"load", "actions", "entries", "prerender", "ssr", "csr", "trailingSlash", "config"},
		"+layout.js":        {"load", "prerender", "ssr", "csr", "trailingSlash", "config"},
		"+layout.server.ts": {"load", "prerender", "ssr", "csr", "trailingSlash", "config"},
		"+server.ts":        {"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "fallback", "entries", "prerender", "trailingSlash", "config"},
		"hooks.server.ts":   {"handle", "handleFetch", "handleError", "handleValidationError", "init"},
		"hooks.client.js":   {"handleError", "init"},
		"hooks.ts":          {"reroute", "transport"},
	}
	for file, names := range allowed {
		for _, name := range names {
			assert.True(t, isSvelteKitExport(name, "export const "+name+" = 1;", "src/"+file, true), "%s in %s", name, file)
		}
	}

	// Disallowed module/export combinations.
	disallowed := []struct {
		file string
		name string
	}{
		{"+page.ts", "actions"},
		{"+page.ts", "GET"},
		{"+page.ts", "handle"},
		{"+page.server.ts", "GET"},
		{"+page.server.ts", "handle"},
		{"+layout.ts", "actions"},
		{"+layout.ts", "entries"},
		{"+layout.ts", "POST"},
		{"+layout.server.ts", "actions"},
		{"+layout.server.ts", "entries"},
		{"+server.ts", "load"},
		{"+server.ts", "actions"},
		{"+server.ts", "ssr"},
		{"+server.ts", "csr"},
		{"+server.ts", "handle"},
		{"hooks.server.ts", "load"},
		{"hooks.server.ts", "GET"},
		{"hooks.server.ts", "reroute"},
		{"hooks.server.ts", "transport"},
		{"hooks.client.ts", "handle"},
		{"hooks.client.ts", "handleFetch"},
		{"hooks.client.ts", "reroute"},
		{"hooks.client.ts", "load"},
		{"hooks.ts", "load"},
		{"hooks.ts", "GET"},
		{"hooks.ts", "handle"},
		{"hooks.ts", "handleError"},
	}
	for _, tc := range disallowed {
		assert.False(t, isSvelteKitExport(tc.name, "export const "+tc.name+" = 1;", "src/"+tc.file, true), "%s must not be exempt in %s", tc.name, tc.file)
	}

	// Hooks modules require SvelteKit context (inSvelteKitHooks == true).
	assert.False(t, isSvelteKitExport("handle", "export function handle() {}", "src/hooks.server.ts", false))
	assert.False(t, isSvelteKitExport("handleError", "export function handleError() {}", "src/hooks.client.ts", false))
	assert.False(t, isSvelteKitExport("reroute", "export function reroute() {}", "src/hooks.ts", false))
	assert.False(t, isSvelteKitExport("reroute", "export function reroute() {}", "src/lib/hooks.ts", false))

	for _, file := range []string{"page.ts", "+pages.ts", "myhooks.ts", "hooks.tsx", "hooks/load.ts"} {
		assert.False(t, isSvelteKitExport("load", "export const load = 1;", file, true), file)
	}
}

func TestDeadCode_Godot(t *testing.T) {
	signals := writeDeadCodeFixture(t, map[string]string{
		"game/project.godot": "config_version=5\n[autoload]\nGlobals=\"*res://Globals.cs\"\n",
		"game/player.gd": `extends Node2D

@onready var sprite = $Sprite

func _ready() -> void:
	helper()

func _physics_process(_delta: float) -> void:
	pass

func helper():
	pass

func _on_button_pressed() -> void:
	pass

func _explode():
	pass

func _swing():
	pass

func HeroNode():
	pass

@rpc("any_peer") func never_called_rpc():
	pass

static func never_called():
	pass

func _never_called_private():
	pass
`,
		// The embedded data line exceeds readFileContent's line limit.
		"game/main.tscn": "[gd_scene format=3]\n[ext_resource type=\"Script\" path=\"res://logic/Enemy.cs\" id=\"1\"]\n[node name=\"HeroNode\" type=\"Node2D\"]\n" +
			"data = \"" + strings.Repeat("A", 2<<20) + "\"\n" +
			`"method": &"_explode"` + "\n" +
			`[connection signal="pressed" from="Button" to="." method="_on_button_pressed" flags=3]` + "\n" +
			`[connection signal="hit" from="Enemy" to="." method="OnEnemyHit"]` + "\n",
		"game/anim.tres":   `"method": &"_swing"` + "\n",
		"game/Globals.cs":  "public partial class Globals : Node\n{\n}\n",
		"game/Detached.cs": "public partial class Detached : Node\n{\n}\n",
		"game/Enemy.cs": `public partial class Enemy : Node2D
{
    public override void _PhysicsProcess(double delta)
    {
    }
    private void OnEnemyHit()
    {
    }
    private void OnNeverConnected()
    {
    }
    private void _Draw()
    {
    }
}
`,
		"game/addons/plugin/tool.gd": "func unused_in_addon():\n\tpass\n",
	}, signal.CollectorOpts{})
	assertDead(t, signals,
		[]string{"HeroNode", "never_called_rpc", "never_called", "_never_called_private", "OnNeverConnected", "_Draw", "Detached"},
		[]string{
			"_ready", "_physics_process", "helper", "_on_button_pressed", "_explode", "_swing",
			"_PhysicsProcess", "OnEnemyHit", "Enemy", "Globals", "unused_in_addon",
		})
	assert.InDelta(t, 0.5, findSignal(signals, "_never_called_private").Confidence, 0.001)
	assert.InDelta(t, 0.4, findSignal(signals, "never_called").Confidence, 0.001)
}

func TestIsGodotVirtual(t *testing.T) {
	for _, name := range []string{
		"_init", "_static_init", "_ready", "_process", "_physics_process", "_input",
		"_unhandled_input", "_enter_tree", "_exit_tree", "_draw", "_notification",
		"_to_string", "_gui_input", "_process_custom_fx", "_get_tooltip",
	} {
		assert.True(t, isGodotVirtual(name, "func "+name+"():", ".gd"), name)
	}
	for _, name := range []string{
		"ready", "_custom",
		// Near-matches that Godot does not invoke in GDScript.
		"_physicsprocess", "_PhysicsProcess", "__ready", "_Ready", "_ready_", "_physics__process",
	} {
		assert.False(t, isGodotVirtual(name, "func "+name+"():", ".gd"), "GDScript must not exempt %s", name)
	}

	assert.False(t, isGodotVirtual("_ready", "def _ready():", ".py"))

	for _, name := range []string{
		"_Ready", "_Process", "_PhysicsProcess", "_GuiInput", "_ProcessCustomFx", "_GetTooltip",
	} {
		assert.True(t, isGodotVirtual(name, "public override void "+name+"()", ".cs"), name)
	}
	assert.False(t, isGodotVirtual("_Draw", "private void _Draw() // not override ", ".cs"))
	for _, name := range []string{
		// Near-matches and GDScript-only spellings that Godot does not invoke in C#.
		"_ready", "_physics_process", "_physicsprocess", "__Ready", "_Ready_",
		"_Physics_Process", "_Init", "_StaticInit", "_ToString",
	} {
		assert.False(t, isGodotVirtual(name, "public override void "+name+"()", ".cs"), "C# must not exempt %s", name)
	}
}

func TestDeadCode_GodotVirtualNearMatches(t *testing.T) {
	t.Run("GDScript flags near-matches and C# spellings", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"game/project.godot": "config_version=5\n",
			"game/player.gd": `extends Node2D

func _ready() -> void:
	pass

func _physics_process(_delta: float) -> void:
	pass

func _physicsprocess(_delta: float) -> void:
	pass

func _PhysicsProcess(_delta: float) -> void:
	pass

func __ready() -> void:
	pass

func _Ready() -> void:
	pass

func _ready_() -> void:
	pass

func _physics__process(_delta: float) -> void:
	pass
`,
		}, signal.CollectorOpts{})

		assertDead(t, signals,
			[]string{"_physicsprocess", "_PhysicsProcess", "__ready", "_Ready", "_ready_", "_physics__process"},
			[]string{"_ready", "_physics_process"})
	})

	t.Run("C# flags near-matches and GDScript spellings", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"game/project.godot": "config_version=5\n",
			"game/Enemy.cs": `public partial class Enemy : Node2D
{
    public override void _Ready()
    {
    }
    public override void _PhysicsProcess(double delta)
    {
    }
    public override void _physics_process(double delta)
    {
    }
    public override void _physicsprocess(double delta)
    {
    }
    public override void __Ready()
    {
    }
    public override void _Ready_()
    {
    }
    public override void _Init()
    {
    }
}
`,
		}, signal.CollectorOpts{})

		assertDead(t, signals,
			[]string{"_physics_process", "_physicsprocess", "__Ready", "_Ready_", "_Init"},
			[]string{"_Ready", "_PhysicsProcess"})
	})
}

func TestDeadCode_GodotCSharpProjectContext(t *testing.T) {
	t.Run("non-Godot C# repo flags underscore override methods", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"src/Program.cs": "public static class Program { public static void Main() {} }\n",
			"src/Worker.cs": `public class Worker : BaseWorker
{
    public override void _Process(double delta)
    {
    }
    public override void _Initialize()
    {
    }
}
`,
		}, signal.CollectorOpts{})
		assertDead(t, signals, []string{"_Process", "_Initialize"}, nil)
	})

	t.Run("nested Godot C# script inherits ancestor project.godot context", func(t *testing.T) {
		signals := writeDeadCodeFixture(t, map[string]string{
			"game/project.godot": "config_version=5\n",
			"game/scripts/actors/Hero.cs": `public partial class Hero : Node2D
{
    public override void _PhysicsProcess(double delta)
    {
    }
    private void _Draw() // override in comment must not exempt
    {
    }
}
`,
			// Non-identifier "method" values in .tres must not emit spurious tokens.
			"game/data.tres": `"method": "ignored unusedPhrase"` + "\n",
			"game/helper.gd": "func unusedPhrase():\n\tpass\n",
		}, signal.CollectorOpts{})
		assertDead(t, signals, []string{"_Draw", "unusedPhrase"}, []string{"_PhysicsProcess"})
	})
}

func TestDeadCode_ReferenceOnlyMaxFiles(t *testing.T) {
	t.Run("svelte files count against file cap", func(t *testing.T) {
		dir := t.TempDir()
		for i := 0; i < 5; i++ {
			name := fmt.Sprintf("comp%d.svelte", i)
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("<script>const x = 1;</script>\n"), 0o600))
		}

		c := &DeadCodeCollector{}
		_, err := c.Collect(context.Background(), dir, signal.CollectorOpts{DeadcodeMaxFiles: 2})
		require.NoError(t, err)
		m := c.Metrics().(*DeadCodeMetrics)
		assert.True(t, m.SkippedCapExceeded)
		assert.Equal(t, 2, m.FilesAnalyzed)
	})

	t.Run("godot resources count against file cap", func(t *testing.T) {
		dir := t.TempDir()
		for i := 0; i < 5; i++ {
			name := fmt.Sprintf("scene%d.tscn", i)
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("[gd_scene format=3]\n"), 0o600))
		}

		c := &DeadCodeCollector{}
		_, err := c.Collect(context.Background(), dir, signal.CollectorOpts{DeadcodeMaxFiles: 2})
		require.NoError(t, err)
		m := c.Metrics().(*DeadCodeMetrics)
		assert.True(t, m.SkippedCapExceeded)
		assert.Equal(t, 2, m.FilesAnalyzed)
	})

	t.Run("reference-only files past cap are not read", func(t *testing.T) {
		dir := t.TempDir()
		files := map[string]string{
			"package.json": `{"private": true}`,
			"a.svelte":     `<script>import { fromA } from './b';</script>` + "\n",
			"b.ts":         "export function fromA() {}\nexport function fromC() {}\n",
			"c.svelte":     `<script>import { fromC } from './b';</script>` + "\n",
		}
		for rel, content := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o600))
		}

		c := &DeadCodeCollector{}
		signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{DeadcodeMaxFiles: 2})
		require.NoError(t, err)
		m := c.Metrics().(*DeadCodeMetrics)
		assert.True(t, m.SkippedCapExceeded)
		assert.Equal(t, 2, m.FilesAnalyzed)
		assertDead(t, signals, []string{"fromC"}, []string{"fromA"})
	})
}

func TestDeadCode_SvelteFileSizeLimit(t *testing.T) {
	origMax := maxSvelteFileBytes
	maxSvelteFileBytes = 128
	t.Cleanup(func() { maxSvelteFileBytes = origMax })

	dir := t.TempDir()
	svelte := "<script>import { earlyRef } from './lib';</script>\n" +
		"<!-- " + strings.Repeat("x", 512) + " -->\n" +
		"<p>{lateRef}</p>\n"
	sveltePath := filepath.Join(dir, "Big.svelte")
	require.NoError(t, os.WriteFile(sveltePath, []byte(svelte), 0o600))

	got, err := readSvelteRefs(sveltePath)
	require.NoError(t, err)
	assert.LessOrEqual(t, int64(len(got)), maxSvelteFileBytes)
	assert.Contains(t, got, "earlyRef")
	assert.NotContains(t, got, "lateRef")
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestExtractGodotRefs_StreamingLimits(t *testing.T) {
	t.Run("drains oversized lines with fixed buffer", func(t *testing.T) {
		origBuf := godotReadBufSize
		godotReadBufSize = 256
		t.Cleanup(func() { godotReadBufSize = origBuf })

		scene := "[gd_scene format=3]\n" +
			"[ext_resource type=\"Script\" path=\"res://logic/Early.cs\" id=\"1\"]\n" +
			"data = \"" + strings.Repeat("A", 32*1024) + "\"\n" +
			`[connection signal="pressed" from="B" to="." method="_after_blob"]` + "\n" +
			`"method": &"_anim_after"` + "\n"

		got, err := extractGodotRefs(strings.NewReader(scene))
		require.NoError(t, err)
		assert.Equal(t, "Early\n_after_blob\n_anim_after\n", got)
	})

	t.Run("enforces scan byte cap on huge resources", func(t *testing.T) {
		origScan := maxGodotScanBytes
		origBuf := godotReadBufSize
		maxGodotScanBytes = 2048
		godotReadBufSize = 256
		t.Cleanup(func() {
			maxGodotScanBytes = origScan
			godotReadBufSize = origBuf
		})

		scene := "[gd_scene format=3]\n" +
			`[connection signal="pressed" from="B" to="." method="_before_limit"]` + "\n" +
			"data = \"" + strings.Repeat("A", 16*1024) + "\"\n" +
			`[connection signal="pressed" from="B" to="." method="_after_limit"]` + "\n"

		cr := &countingReader{r: strings.NewReader(scene)}
		got, err := extractGodotRefs(io.LimitReader(cr, maxGodotScanBytes))
		require.NoError(t, err)
		assert.LessOrEqual(t, cr.read, maxGodotScanBytes)
		assert.Contains(t, got, "_before_limit")
		assert.NotContains(t, got, "_after_limit")

		// Also exercise readGodotRefs end-to-end against a file on disk.
		dir := t.TempDir()
		scenePath := filepath.Join(dir, "huge.tres")
		require.NoError(t, os.WriteFile(scenePath, []byte(scene), 0o600))
		gotFile, err := readGodotRefs(scenePath)
		require.NoError(t, err)
		assert.Contains(t, gotFile, "_before_limit")
		assert.NotContains(t, gotFile, "_after_limit")
	})

	t.Run("deduplicates and caps retained reference output", func(t *testing.T) {
		origRefMax := maxGodotRefBytes
		maxGodotRefBytes = 64
		t.Cleanup(func() { maxGodotRefBytes = origRefMax })

		var sb strings.Builder
		for i := 0; i < 50; i++ {
			sb.WriteString(`[connection signal="pressed" from="B" to="." method="same_handler"]` + "\n")
		}
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "[connection signal=\"pressed\" from=\"B\" to=\".\" method=\"handler_%02d\"]\n", i)
		}

		got, err := extractGodotRefs(strings.NewReader(sb.String()))
		require.NoError(t, err)
		assert.LessOrEqual(t, len(got), maxGodotRefBytes)
		assert.Equal(t, 1, strings.Count(got, "same_handler"), "duplicate refs should be deduplicated")
		assert.Contains(t, got, "handler_00")
		assert.NotContains(t, got, "handler_49")
	})

	t.Run("binary reference-only files are skipped", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "blob.tres"), []byte("bad\x00binary\x00data"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "blob.svelte"), []byte("bad\x00binary\x00data"), 0o600))

		c := &DeadCodeCollector{}
		_, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		m := c.Metrics().(*DeadCodeMetrics)
		assert.Equal(t, 0, m.FilesAnalyzed)
	})
}

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestDeadCode_NonRegularFilesRejected(t *testing.T) {
	dir := t.TempDir()
	// Directories are non-regular on every platform.
	assert.False(t, isRegularFile(dir))
	_, err := openRegularFile(dir)
	assert.Error(t, err)
	_, err = readBoundedFile(dir, maxSvelteFileBytes)
	assert.Error(t, err)
	_, err = readGodotRefs(dir)
	assert.Error(t, err)
	_, err = readFileContent(dir)
	assert.Error(t, err)

	// Simulated named pipe (FIFO) must be rejected before FS.Open is called.
	origFS := FS
	t.Cleanup(func() { FS = origFS })

	opened := false
	FS = &testable.MockFileSystem{
		StatFn: func(name string) (os.FileInfo, error) {
			return fakeFileInfo{name: filepath.Base(name), mode: os.ModeNamedPipe | 0o600}, nil
		},
		OpenFn: func(name string) (*os.File, error) {
			opened = true
			return nil, fmt.Errorf("unexpected open of non-regular file %s", name)
		},
	}

	assert.False(t, isRegularFile("/fake/scene.tscn"))
	_, err = openRegularFile("/fake/scene.tscn")
	assert.Error(t, err)
	_, err = readBoundedFile("/fake/package.json", maxSvelteFileBytes)
	assert.Error(t, err)
	_, err = readGodotRefs("/fake/scene.tscn")
	assert.Error(t, err)
	_, err = readFileContent("/fake/app.ts")
	assert.Error(t, err)
	assert.False(t, opened, "FS.Open must not be called on non-regular files")
}
