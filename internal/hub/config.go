package hub

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Host          string
	Port          int
	DataDir       string
	ClaudeDir     string
	ClaudeJSON    string
	ClaudeBin     string
	AllowedLogins []string
}

// LoadConfig reads every setting from environment variables (see the README for the list).
func LoadConfig(getenv func(string) string) Config {
	home, _ := os.UserHomeDir()
	// Claude Code reads both files from CLAUDE_CONFIG_DIR when it is set.
	configDir := getenv("CLAUDE_CONFIG_DIR")
	c := Config{
		Host:      or(getenv("CAM_HOST"), "127.0.0.1"),
		Port:      4330,
		DataDir:   or(getenv("CAM_DATA_DIR"), filepath.Join(home, ".claude-accounts-manager")),
		ClaudeDir: or(getenv("CAM_CLAUDE_DIR"), configDir, filepath.Join(home, ".claude")),
		ClaudeBin: getenv("CAM_CLAUDE_BIN"),
	}
	if p, err := strconv.Atoi(getenv("CAM_PORT")); err == nil {
		c.Port = p
	}
	c.ClaudeJSON = getenv("CAM_CLAUDE_JSON")
	if c.ClaudeJSON == "" {
		if configDir != "" {
			c.ClaudeJSON = filepath.Join(configDir, ".claude.json")
		} else {
			c.ClaudeJSON = filepath.Join(home, ".claude.json")
		}
	}
	if c.ClaudeBin == "" {
		c.ClaudeBin = findOnPath("claude", getenv("PATH"))
	}
	if c.ClaudeBin == "" {
		c.ClaudeBin = filepath.Join(home, ".local/bin/claude")
	}
	for _, s := range strings.Split(getenv("CAM_ALLOWED_LOGINS"), ",") {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			c.AllowedLogins = append(c.AllowedLogins, s)
		}
	}
	return c
}

func or(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func findOnPath(name, envPath string) string {
	for _, dir := range filepath.SplitList(envPath) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}
