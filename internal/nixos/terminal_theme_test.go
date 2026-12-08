package nixos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/limanix/client/internal/terminal"
)

func TestReadTerminalColors(t *testing.T) {
	const namedRuntime = `{"theme":{"name":"solarized-light"},"anotherField":true}`
	const namedPalette = `
[other]
foreground = "#000000"
background = "#ffffff"

[solarized-light]
foreground = "#586E75"
background = "#fdf6e3"
accent = "#268bd2"
dark = false
`
	const indexedPalette = `
solarized-light = [
    "#000000", "#010101", "#020202", "#030303",
    "#040404", "#050505", "#060606", "#070707",
    "#080808", "#090909", "#0A0A0A", "#0b0b0b",
    "#0c0c0c", "#0d0d0d", "#0e0e0e", "#0f0f0f",
]
`
	legacy := terminal.Colors{Foreground: "#586E75", Background: "#fdf6e3"}
	indexed := legacy
	indexed.Palette = [terminal.PaletteSize]string{
		"#000000", "#010101", "#020202", "#030303",
		"#040404", "#050505", "#060606", "#070707",
		"#080808", "#090909", "#0A0A0A", "#0b0b0b",
		"#0c0c0c", "#0d0d0d", "#0e0e0e", "#0f0f0f",
	}
	for _, test := range []struct {
		name      string
		runtime   string
		palette   string
		indexed   string
		want      terminal.Colors
		wantError bool
	}{
		{name: "named theme", runtime: namedRuntime, palette: namedPalette, indexed: indexedPalette, want: indexed},
		{name: "legacy named theme", runtime: namedRuntime, palette: namedPalette, want: legacy},
		{name: "system theme without catalog", runtime: `{"theme":{"name":"system"}}`},
		{name: "system ignores malformed indexed palette", runtime: `{"theme":{"name":"system"}}`, palette: namedPalette, indexed: `malformed = [`},
		{name: "missing theme without catalog", runtime: `{}`},
		{name: "missing name without catalog", runtime: `{"theme":{}}`},
		{name: "missing runtime", wantError: true},
		{name: "invalid runtime", runtime: `{"theme":`, wantError: true},
		{name: "missing palette", runtime: namedRuntime, wantError: true},
		{name: "invalid palette", runtime: namedRuntime, palette: `[solarized-light`, wantError: true},
		{name: "unknown theme", runtime: `{"theme":{"name":"not-in-catalog"}}`, palette: namedPalette, wantError: true},
		{name: "incomplete palette", runtime: namedRuntime, palette: "[solarized-light]\nbackground = '#fdf6e3'", wantError: true},
		{name: "short color", runtime: namedRuntime, palette: "[solarized-light]\nforeground = '#123'\nbackground = '#fdf6e3'", wantError: true},
		{name: "invalid indexed TOML", runtime: namedRuntime, palette: namedPalette, indexed: `solarized-light = [`, wantError: true},
		{name: "missing indexed row", runtime: namedRuntime, palette: namedPalette, indexed: `other = ["#000000"]`, wantError: true},
		{name: "short indexed row", runtime: namedRuntime, palette: namedPalette, indexed: `solarized-light = ["#000000"]`, wantError: true},
		{name: "long indexed row", runtime: namedRuntime, palette: namedPalette, indexed: strings.Replace(indexedPalette, `"#0f0f0f",`, `"#0f0f0f", "#101010",`, 1), wantError: true},
		{name: "unsafe indexed color", runtime: namedRuntime, palette: namedPalette, indexed: strings.Replace(indexedPalette, `"#0f0f0f"`, `"#0f0f0f\u001b"`, 1), wantError: true},
		{
			name:    "control character in color",
			runtime: namedRuntime,
			palette: `
[solarized-light]
foreground = "#586e75"
background = "#fdf6e3\u001b"
`,
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			generation := t.TempDir()
			for name, contents := range map[string]string{
				"flake/runtime.json":                               test.runtime,
				"flake/modules/lmx/_shared/themes.toml":            test.palette,
				"flake/modules/lmx/_shared/terminal-palettes.toml": test.indexed,
			} {
				if contents == "" {
					continue
				}
				path := filepath.Join(generation, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			colors, err := ReadTerminalColors(generation)
			if (err != nil) != test.wantError || colors != test.want {
				t.Fatalf("ReadTerminalColors = (%+v, %v), want (%+v, error=%t)", colors, err, test.want, test.wantError)
			}
		})
	}
}
