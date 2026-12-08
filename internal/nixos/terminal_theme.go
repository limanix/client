package nixos

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/limanix/client/internal/terminal"
	"github.com/pelletier/go-toml/v2"
)

var terminalColorPattern = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// ReadTerminalColors returns the generation's named theme. Older generations supply only
// foreground and background. An empty or system theme keeps the terminal's own colors.
func ReadTerminalColors(generationDir string) (terminal.Colors, error) {
	flakeDir := filepath.Join(generationDir, "flake")
	data, err := os.ReadFile(filepath.Join(flakeDir, "runtime.json"))
	if err != nil {
		return terminal.Colors{}, fmt.Errorf("read generation theme: %w", err)
	}

	var runtime struct {
		Theme runtimeTheme `json:"theme"`
	}
	if err = json.Unmarshal(data, &runtime); err != nil {
		return terminal.Colors{}, fmt.Errorf("decode generation runtime.json: %w", err)
	}
	name := runtime.Theme.Name
	if name == "" || name == "system" {
		return terminal.Colors{}, nil
	}

	shared := filepath.Join(flakeDir, "modules", "lmx", "_shared")
	data, err = os.ReadFile(filepath.Join(shared, "themes.toml"))
	if err != nil {
		return terminal.Colors{}, fmt.Errorf("read generation theme palette: %w", err)
	}

	var themes map[string]struct {
		Foreground string `toml:"foreground"`
		Background string `toml:"background"`
	}
	if err = toml.Unmarshal(data, &themes); err != nil {
		return terminal.Colors{}, fmt.Errorf("decode generation themes.toml: %w", err)
	}
	theme, ok := themes[name]
	if !ok {
		return terminal.Colors{}, fmt.Errorf("theme %q is missing from generation themes.toml", name)
	}
	if !terminalColorPattern.MatchString(theme.Foreground) || !terminalColorPattern.MatchString(theme.Background) {
		return terminal.Colors{}, fmt.Errorf("theme %q must define foreground and background as #rrggbb", name)
	}

	palette, err := readTerminalPalette(shared, name)
	if err != nil {
		return terminal.Colors{}, err
	}
	return terminal.Colors{Foreground: theme.Foreground, Background: theme.Background, Palette: palette}, nil
}

func readTerminalPalette(shared, name string) (palette [terminal.PaletteSize]string, err error) {
	data, err := os.ReadFile(filepath.Join(shared, "terminal-palettes.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return palette, nil
	}
	if err != nil {
		return palette, fmt.Errorf("read generation terminal-palettes.toml: %w", err)
	}

	var palettes map[string][]string
	if err = toml.Unmarshal(data, &palettes); err != nil {
		return palette, fmt.Errorf("decode generation terminal-palettes.toml: %w", err)
	}
	colors := palettes[name]
	if len(colors) != len(palette) {
		return palette, fmt.Errorf("theme %q must define %d indexed colors", name, len(palette))
	}
	for index, color := range colors {
		if !terminalColorPattern.MatchString(color) {
			return palette, fmt.Errorf("theme %q indexed color %d must be #rrggbb", name, index)
		}
	}
	copy(palette[:], colors)
	return palette, nil
}
