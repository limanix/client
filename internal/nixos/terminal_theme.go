package nixos

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/pelletier/go-toml/v2"
)

var terminalColorPattern = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// ReadTerminalColors returns the foreground and background of the generation's named theme.
// An empty or system theme returns two empty strings so the terminal keeps its own colors.
func ReadTerminalColors(generationDir string) (foreground, background string, err error) {
	flakeDir := filepath.Join(generationDir, "flake")
	data, err := os.ReadFile(filepath.Join(flakeDir, "runtime.json"))
	if err != nil {
		return "", "", fmt.Errorf("read generation theme: %w", err)
	}

	var runtime struct {
		Theme runtimeTheme `json:"theme"`
	}
	if err = json.Unmarshal(data, &runtime); err != nil {
		return "", "", fmt.Errorf("decode generation runtime.json: %w", err)
	}
	name := runtime.Theme.Name
	if name == "" || name == "system" {
		return "", "", nil
	}

	data, err = os.ReadFile(filepath.Join(flakeDir, "modules", "lmx", "_shared", "themes.toml"))
	if err != nil {
		return "", "", fmt.Errorf("read generation theme palette: %w", err)
	}

	var themes map[string]struct {
		Foreground string `toml:"foreground"`
		Background string `toml:"background"`
	}
	if err = toml.Unmarshal(data, &themes); err != nil {
		return "", "", fmt.Errorf("decode generation themes.toml: %w", err)
	}
	palette, ok := themes[name]
	if !ok {
		return "", "", fmt.Errorf("theme %q is missing from generation themes.toml", name)
	}
	if !terminalColorPattern.MatchString(palette.Foreground) || !terminalColorPattern.MatchString(palette.Background) {
		return "", "", fmt.Errorf("theme %q must define foreground and background as #rrggbb", name)
	}
	return palette.Foreground, palette.Background, nil
}
