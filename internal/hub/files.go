package hub

// Claude Code's own files. On Linux it keeps the login in <claude dir>/.credentials.json
// ("claudeAiOauth") and the account profile in ~/.claude.json ("oauthAccount"). Running Claude
// processes check the credentials file's mtime before using their token and reload it when it
// changes, which is what makes a switch take effect without restarting anything.

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

type ClaudeFiles struct {
	ClaudeDir   string
	ClaudeJSON  string
	BackupDir   string
	KeepBackups int
	CredsFile   string
}

func NewClaudeFiles(claudeDir, claudeJSON, backupDir string) *ClaudeFiles {
	return &ClaudeFiles{
		ClaudeDir:   claudeDir,
		ClaudeJSON:  claudeJSON,
		BackupDir:   backupDir,
		KeepBackups: 30,
		CredsFile:   filepath.Join(claudeDir, ".credentials.json"),
	}
}

func readObj(file string) *jsonx.Obj {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	o, err := jsonx.ParseObj(b)
	if err != nil {
		return nil
	}
	return o
}

// LiveLogin is the login Claude Code is using now.
type LiveLogin struct {
	Raw   *jsonx.Obj
	OAuth *OAuth
}

// ReadLive returns the login Claude Code uses now, or nil.
func (f *ClaudeFiles) ReadLive() *LiveLogin {
	raw := readObj(f.CredsFile)
	if raw == nil {
		return nil
	}
	l := &LiveLogin{Raw: raw}
	if v := raw.Get("claudeAiOauth"); v != nil && string(v) != "null" {
		var o OAuth
		if json.Unmarshal(v, &o) == nil {
			l.OAuth = &o
		}
	}
	return l
}

// WriteAccount replaces the account part of .credentials.json, keeping every other key.
func (f *ClaudeFiles) WriteAccount(c *Creds) error {
	cur := readObj(f.CredsFile)
	if cur == nil {
		cur = &jsonx.Obj{}
	}
	for _, k := range claude.AccountKeys {
		cur.Delete(k)
	}
	part := c.Obj()
	for _, k := range part.Keys() {
		cur.Set(k, part.Get(k))
	}
	if err := os.MkdirAll(f.ClaudeDir, 0o700); err != nil {
		return err
	}
	return jsonx.WriteJSONAtomic(f.CredsFile, cur, 0o600)
}

func (f *ClaudeFiles) Backup(reason string) {
	b, err := os.ReadFile(f.CredsFile)
	if err != nil {
		return
	}
	if err := os.MkdirAll(f.BackupDir, 0o700); err != nil {
		log.Printf("backup failed: %v", err)
		return
	}
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(time.UnixMilli(nowMs()).UTC().Format("2006-01-02T15:04:05.000Z"))
	name := filepath.Join(f.BackupDir, "credentials."+stamp+"."+reason+".json")
	if err := os.WriteFile(name, b, 0o600); err != nil {
		log.Printf("backup failed: %v", err)
		return
	}
	os.Chmod(name, 0o600)
	entries, _ := os.ReadDir(f.BackupDir)
	var files []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "credentials.") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for i := 0; i < len(files)-f.KeepBackups; i++ {
		os.Remove(filepath.Join(f.BackupDir, files[i]))
	}
}

// SetOauthAccount points ~/.claude.json "oauthAccount" at this account. True if the file changed.
func (f *ClaudeFiles) SetOauthAccount(oauthAccount json.RawMessage) bool {
	return claude.SetOauthAccount(f.ClaudeJSON, oauthAccount)
}
