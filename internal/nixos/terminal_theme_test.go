package nixos

import (
	"os"
	"path/filepath"
	"testing"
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
	for _, test := range []struct {
		name       string
		runtime    string
		palette    string
		foreground string
		background string
		wantError  bool
	}{
		{name: "named theme", runtime: namedRuntime, palette: namedPalette, foreground: "#586E75", background: "#fdf6e3"},
		{name: "system theme without catalog", runtime: `{"theme":{"name":"system"}}`},
		{name: "missing theme without catalog", runtime: `{}`},
		{name: "missing name without catalog", runtime: `{"theme":{}}`},
		{name: "missing runtime", wantError: true},
		{name: "invalid runtime", runtime: `{"theme":`, wantError: true},
		{name: "missing palette", runtime: namedRuntime, wantError: true},
		{name: "invalid palette", runtime: namedRuntime, palette: `[solarized-light`, wantError: true},
		{name: "unknown theme", runtime: `{"theme":{"name":"not-in-catalog"}}`, palette: namedPalette, wantError: true},
		{name: "incomplete palette", runtime: namedRuntime, palette: "[solarized-light]\nbackground = '#fdf6e3'", wantError: true},
		{name: "short color", runtime: namedRuntime, palette: "[solarized-light]\nforeground = '#123'\nbackground = '#fdf6e3'", wantError: true},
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
				"flake/runtime.json":                    test.runtime,
				"flake/modules/lmx/_shared/themes.toml": test.palette,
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

			foreground, background, err := ReadTerminalColors(generation)
			if (err != nil) != test.wantError || foreground != test.foreground || background != test.background {
				t.Fatalf("ReadTerminalColors = (%q, %q, %v), want (%q, %q, error=%t)",
					foreground, background, err, test.foreground, test.background, test.wantError)
			}
		})
	}
}
