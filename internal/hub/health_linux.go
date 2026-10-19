package hub

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

func processWarnings(ignore func(pid int) bool) []string {
	var out []string
	seen := map[string]bool{}
	entries, _ := os.ReadDir("/proc")
	uid := uint32(os.Getuid())
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || (ignore != nil && ignore(pid)) {
			continue
		}
		dir := "/proc/" + e.Name()
		st, err := os.Stat(dir)
		if err != nil {
			continue
		}
		if s, ok := st.Sys().(*syscall.Stat_t); !ok || s.Uid != uid {
			continue
		}
		exe, err := os.Readlink(dir + "/exe")
		if err != nil || !strings.Contains(exe, "claude") {
			continue
		}
		env, err := os.ReadFile(dir + "/environ")
		if err != nil {
			continue
		}
		vars := strings.Split(string(env), "\x00")
		for _, v := range append(append([]string{}, authEnv...), "CLAUDE_CONFIG_DIR") {
			if seen[v] || !hasVar(vars, v) {
				continue
			}
			seen[v] = true
			if v == "CLAUDE_CONFIG_DIR" {
				out = append(out, "A running Claude process uses CLAUDE_CONFIG_DIR, so it reads a different login; switching won’t affect it.")
			} else {
				out = append(out, "A running Claude process has "+v+" set. It overrides the subscription login (and may bill API credits); switching won’t affect it.")
			}
		}
	}
	return out
}

func hasVar(env []string, name string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, name+"=") {
			return true
		}
	}
	return false
}
