package agent

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// binaryPath is where the service runs the agent from: a copy next to its config, so it doesn't
// depend on where setup was run from.
func binaryPath() string {
	name := "claude-accounts-manager"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(Dir(), name)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;").Replace(s)
}

func installService(bin string) (string, error) {
	switch runtime.GOOS {
	case "linux":
		unitDir := filepath.Join(home(), ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0o755); err != nil {
			return "", err
		}
		unit := fmt.Sprintf("[Unit]\nDescription=Claude Accounts Manager agent\nAfter=network-online.target\n\n[Service]\nExecStart=\"%s\" agent run\nRestart=always\nRestartSec=10\nNice=10\n\n[Install]\nWantedBy=default.target\n", bin)
		if err := os.WriteFile(filepath.Join(unitDir, service+".service"), []byte(unit), 0o644); err != nil {
			return "", err
		}
		for _, args := range [][]string{{"--user", "daemon-reload"}, {"--user", "enable", "--now", service}, {"--user", "restart", service}} {
			if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
				return "", fmt.Errorf("systemctl %s: %v %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
		}
		return fmt.Sprintf("systemd user service %q. To keep it running while you're logged out: loginctl enable-linger $USER", service), nil
	case "darwin":
		plist := filepath.Join(home(), "Library", "LaunchAgents", macLabel+".plist")
		logFile := filepath.Join(Dir(), "agent.log")
		xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>agent</string><string>run</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, macLabel, xmlEscape(bin), xmlEscape(logFile), xmlEscape(logFile))
		if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(plist, []byte(xml), 0o644); err != nil {
			return "", err
		}
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		exec.Command("launchctl", "bootout", domain+"/"+macLabel).Run()
		if out, err := exec.Command("launchctl", "bootstrap", domain, plist).CombinedOutput(); err != nil {
			return "", fmt.Errorf("launchctl bootstrap: %v %s", err, strings.TrimSpace(string(out)))
		}
		return fmt.Sprintf("launchd agent %q, log in %s", macLabel, logFile), nil
	case "windows":
		// A scheduled task at logon, started through wscript so no console window stays open.
		vbs := filepath.Join(Dir(), "run-hidden.vbs")
		script := fmt.Sprintf("CreateObject(\"WScript.Shell\").Run \"\"\"%s\"\" agent run\", 0, False\r\n", bin)
		if err := os.WriteFile(vbs, []byte(script), 0o644); err != nil {
			return "", err
		}
		if out, err := exec.Command("schtasks", "/Create", "/F", "/SC", "ONLOGON", "/TN", winTask, "/TR", fmt.Sprintf("wscript.exe \"%s\"", vbs)).CombinedOutput(); err != nil {
			return "", fmt.Errorf("schtasks: %v %s", err, strings.TrimSpace(string(out)))
		}
		exec.Command("schtasks", "/Run", "/TN", winTask).Run()
		return fmt.Sprintf("scheduled task %q (runs at logon)", winTask), nil
	}
	return "", fmt.Errorf("no service support for %s", runtime.GOOS)
}

func removeService() {
	switch runtime.GOOS {
	case "linux":
		exec.Command("systemctl", "--user", "disable", "--now", service).Run()
		os.Remove(filepath.Join(home(), ".config", "systemd", "user", service+".service"))
		exec.Command("systemctl", "--user", "daemon-reload").Run()
	case "darwin":
		exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), macLabel)).Run()
		os.Remove(filepath.Join(home(), "Library", "LaunchAgents", macLabel+".plist"))
	case "windows":
		exec.Command("schtasks", "/End", "/TN", winTask).Run()
		exec.Command("schtasks", "/Delete", "/F", "/TN", winTask).Run()
	}
}

// copySelf puts this binary at dest (temp file + rename, so a running copy isn't disturbed).
func copySelf(dest string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if s, err := filepath.EvalSymlinks(self); err == nil {
		self = s
	}
	if d, err := filepath.EvalSymlinks(dest); err == nil && d == self {
		return nil
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dest + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

const setupUsage = `Usage: claude-accounts-manager agent setup <hub url> <code> [--name "My laptop"]`

// Setup pairs this machine with the hub and installs the agent as a background service. Without
// arguments it reinstalls the service for the existing pairing (after an update, say).
func Setup(args []string) error {
	var pos []string
	name := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--name" && i+1 < len(args) {
			name = args[i+1]
			i++
		} else if !strings.HasPrefix(args[i], "--") {
			pos = append(pos, args[i])
		}
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	var cfg Config
	if len(pos) == 0 {
		c, found := readConfig()
		if !found || c.Hub == "" || c.Token == "" {
			return errors.New(setupUsage)
		}
		cfg = *c
		fmt.Printf("Using the existing pairing with %s as %q.\n", cfg.Hub, cfg.Name)
	} else {
		if len(pos) < 2 {
			return errors.New(setupUsage)
		}
		hub, code := pos[0], pos[1]
		u, err := url.Parse(hub)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("%q isn't a hub address like https://hub.example.ts.net", hub)
		}
		hostname, _ := os.Hostname()
		var r struct {
			Token     string `json:"token"`
			MachineID string `json:"machineId"`
			Name      string `json:"name"`
		}
		if err := post(hub, "/agent/pair", map[string]any{"code": code, "name": name, "os": platform(), "hostname": hostname}, "", 20*time.Second, &r); err != nil {
			return err
		}
		cfg = Config{Hub: u.Scheme + "://" + u.Host, Token: r.Token, MachineID: r.MachineID, Name: r.Name, ClaudeConfigDir: os.Getenv("CLAUDE_CONFIG_DIR")}
		if err := jsonx.WriteJSONAtomic(configFile(), cfg, 0o600); err != nil {
			return err
		}
		fmt.Printf("Paired with %s as %q.\n", cfg.Hub, r.Name)
	}
	removeService() // so the copy below can replace a running one (Windows locks running files)
	bin := binaryPath()
	if err := copySelf(bin); err != nil {
		return fmt.Errorf("couldn't copy the agent to %s: %v", bin, err)
	}
	// First check-in now, so the dashboard shows this machine and its current login right away.
	p := cfg.paths()
	st := &SyncState{Wrote: cfg.Wrote}
	res, err := SyncOnce(SyncOptions{Config: cfg, Store: NewCredStore(runtime.GOOS, p, ""), Paths: p, State: st, BackupDir: filepath.Join(Dir(), "backups")})
	if err != nil {
		fmt.Printf("First check-in failed (%v); the service will retry.\n", err)
	} else {
		if st.Wrote != cfg.Wrote {
			cfg.Wrote = st.Wrote
			jsonx.WriteJSONAtomic(configFile(), cfg, 0o600)
		}
		if res.Account != nil {
			who := res.Account.Email
			if who == "" {
				who = res.Account.Name
			}
			fmt.Printf("Claude Code here uses %s.\n", who)
		} else {
			fmt.Println("No account chosen for this machine yet: pick one in the dashboard.")
		}
	}
	how, err := installService(bin)
	if err != nil {
		fmt.Printf("Couldn't install a background service (%v). Run it yourself: \"%s\" agent run\n", err, bin)
		return nil
	}
	fmt.Printf("Running in the background as a %s.\n", how)
	return nil
}

// Status prints the pairing and the login Claude Code has here.
func Status() error {
	cfg, found := readConfig()
	if !found {
		fmt.Println("Not set up.")
		return nil
	}
	p := cfg.paths()
	cur, _ := NewCredStore(runtime.GOOS, p, "").Read()
	tok := liveToken(cur)
	var cj struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	jsonx.ReadJSON(p.ClaudeJSON, &cj)
	login := "none"
	if tok != "" {
		login = cj.OAuthAccount.EmailAddress
		if login == "" {
			login = "signed in"
		}
		if claude.TokenHash(tok) == cfg.Wrote {
			login += " (set by the hub)"
		} else {
			login += " (not set by the hub)"
		}
	}
	fmt.Printf("Hub:     %s\nMachine: %s\nLogin:   %s\nAgent:   %s\n", cfg.Hub, cfg.Name, login, Version)
	return nil
}

// Uninstall removes the service and forgets the hub.
func Uninstall() error {
	removeService()
	os.Remove(configFile())
	os.Remove(filepath.Join(Dir(), "tokens.json"))
	fmt.Println("Agent removed. Claude Code keeps its current login until it expires; then run `claude /login` to sign in normally.")
	return nil
}
