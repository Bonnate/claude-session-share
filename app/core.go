package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	guidRx     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	localRx    = regexp.MustCompile(`^local_([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.json$`)
	curAcctRx  = regexp.MustCompile(`"lastKnownAccountUuid"\s*:\s*"([0-9a-f-]{36})"`)
	idbEmailRx = regexp.MustCompile(`uuid"\$([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})"(?s:.)email_address"(?s:.)`)
	emailRx    = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)
)

// App holds injectable locations so tests can use temp dirs.
type App struct {
	ConfigDir   string // tool data: accounts.json, move.log, backup/
	TrashDir    string // trash parent
	TrashPrefix string // prefix of trashed item name (mac: "claude-session-move-")
	Home        string // user home (for ~/.claude.json)
	ExeDir      string // folder of the executable (accounts.json import)
	RootsFn     func() []string
	Now         func() time.Time

	moveMu sync.Mutex
	logMu  sync.Mutex
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func NewApp() (*App, error) {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return newAppAt(filepath.Join(cfg, "ClaudeSessionMove"))
}

// newAppAt is NewApp with an explicit tool data folder (move.log, backup/, accounts.json).
func newAppAt(configDir string) (*App, error) {
	home, _ := os.UserHomeDir()
	a := &App{ConfigDir: configDir, Home: home}
	if runtime.GOOS == "windows" {
		a.TrashDir = `C:\TRASH\claude-session-move`
	} else {
		a.TrashDir = filepath.Join(home, ".Trash")
		a.TrashPrefix = "claude-session-move-"
	}
	if exe, err := os.Executable(); err == nil {
		a.ExeDir = filepath.Dir(exe)
	}
	if err := os.MkdirAll(a.ConfigDir, 0o755); err != nil {
		return nil, err
	}
	return a, nil
}

// ---------- log ----------

func (a *App) Logf(format string, args ...any) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	_ = os.MkdirAll(a.ConfigDir, 0o755)
	f, err := os.OpenFile(filepath.Join(a.ConfigDir, "move.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s  %s\n", a.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	_ = f.Sync()
}

// ---------- roots / accounts ----------

func (a *App) Roots() []string {
	if a.RootsFn != nil {
		return a.RootsFn()
	}
	var roots []string
	add := func(p string) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			roots = append(roots, p)
		}
	}
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			ents, _ := os.ReadDir(filepath.Join(la, "Claude-Data"))
			for _, e := range ents {
				if e.IsDir() {
					add(filepath.Join(la, "Claude-Data", e.Name(), "claude-code-sessions"))
				}
			}
		}
		if ad := os.Getenv("APPDATA"); ad != "" {
			add(filepath.Join(ad, "Claude", "claude-code-sessions"))
		}
	} else {
		sup := filepath.Join(a.Home, "Library", "Application Support")
		add(filepath.Join(sup, "Claude", "claude-code-sessions"))
		ents, _ := os.ReadDir(filepath.Join(sup, "Claude-Data"))
		for _, e := range ents {
			if e.IsDir() {
				add(filepath.Join(sup, "Claude-Data", e.Name(), "claude-code-sessions"))
			}
		}
	}
	return roots
}

// newestMod returns the newest session file mtime under a root.
func newestMod(root string) time.Time {
	var best time.Time
	for _, acct := range guidDirs(root) {
		for _, org := range guidDirs(filepath.Join(root, acct)) {
			ents, _ := os.ReadDir(filepath.Join(root, acct, org))
			for _, e := range ents {
				if localRx.MatchString(e.Name()) {
					if info, err := e.Info(); err == nil && info.ModTime().After(best) {
						best = info.ModTime()
					}
				}
			}
		}
	}
	return best
}

// DefaultRoot picks the root with the newest session file.
func DefaultRoot(roots []string) string {
	best, bestT := "", time.Time{}
	for i, r := range roots {
		t := newestMod(r)
		if i == 0 || t.After(bestT) {
			best, bestT = r, t
		}
	}
	return best
}

func guidDirs(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && guidRx.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

func (a *App) validRoot(root string) error {
	for _, r := range a.Roots() {
		if r == root {
			return nil
		}
	}
	return errors.New("unknown session folder")
}

func orgsOf(root, acct string) []string { return guidDirs(filepath.Join(root, acct)) }

// CurrentAccount reads only lastKnownAccountUuid from the app's config.json.
func CurrentAccount(root string) string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "config.json"))
	if err != nil {
		return ""
	}
	if m := curAcctRx.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// ---------- names ----------

func (a *App) namesPath() string { return filepath.Join(a.ConfigDir, "accounts.json") }

func readNameFile(p string) map[string]string {
	m := map[string]string{}
	b, err := os.ReadFile(p)
	if err != nil {
		return m
	}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	_ = json.Unmarshal(b, &m)
	return m
}

func (a *App) ReadNames() map[string]string { return readNameFile(a.namesPath()) }

func (a *App) SaveNames(m map[string]string) error {
	if err := os.MkdirAll(a.ConfigDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "    ")
	if err != nil {
		return err
	}
	tmp := a.namesPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, a.namesPath())
}

// ImportExeNames merges accounts.json next to the executable (missing entries only).
func (a *App) ImportExeNames() {
	if a.ExeDir == "" {
		return
	}
	p := filepath.Join(a.ExeDir, "accounts.json")
	if p == a.namesPath() {
		return
	}
	src := readNameFile(p)
	if len(src) == 0 {
		return
	}
	names := a.ReadNames()
	changed := false
	for k, v := range src {
		if _, ok := names[k]; !ok && guidRx.MatchString(k) && v != "" {
			names[k] = v
			changed = true
		}
	}
	if changed {
		_ = a.SaveNames(names)
		a.Logf("names imported from %s", p)
	}
}

// DetectNames fills names for accounts that have none. Returns true if changed.
func (a *App) DetectNames(root string, names map[string]string) bool {
	h := a.detectHomeName(names)
	i := a.detectIDBNames(root, names)
	return h || i
}

// detectHomeName: ~/.claude.json oauthAccount.accountUuid + emailAddress only.
func (a *App) detectHomeName(names map[string]string) bool {
	changed := false
	if a.Home != "" {
		if b, err := os.ReadFile(filepath.Join(a.Home, ".claude.json")); err == nil {
			var v struct {
				OauthAccount struct {
					AccountUuid  string `json:"accountUuid"`
					EmailAddress string `json:"emailAddress"`
				} `json:"oauthAccount"`
			}
			if json.Unmarshal(b, &v) == nil {
				o := v.OauthAccount
				if guidRx.MatchString(o.AccountUuid) && emailRx.MatchString(o.EmailAddress) && names[o.AccountUuid] == "" {
					names[o.AccountUuid] = o.EmailAddress
					changed = true
				}
			}
		}
	}
	return changed
}

// detectIDBNames: the app's IndexedDB cache next to the sessions root (<data>\IndexedDB).
func (a *App) detectIDBNames(root string, names map[string]string) bool {
	changed := false
	if root == "" {
		return false
	}
	idb := filepath.Join(filepath.Dir(root), "IndexedDB")
	_ = filepath.WalkDir(idb, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() >= 64<<20 || info.Size() < 40 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(b, []byte("email_address")) {
			return nil
		}
		for id, email := range ExtractEmails(b) {
			if names[id] == "" {
				names[id] = email
				changed = true
			}
		}
		return nil
	})
	return changed
}

// ExtractEmails scans raw bytes (decoded 1:1 as latin1) for uuid/email_address pairs.
func ExtractEmails(b []byte) map[string]string {
	rs := make([]rune, len(b))
	for i, c := range b {
		rs[i] = rune(c)
	}
	s := string(rs)
	out := map[string]string{}
	for _, m := range idbEmailRx.FindAllStringSubmatchIndex(s, -1) {
		id := s[m[2]:m[3]]
		end := m[1]
		l, _ := utf8.DecodeLastRuneInString(s[:end])
		n := int(l)
		if n < 5 || n > 120 {
			continue
		}
		raw := make([]byte, 0, n)
		pos := end
		ok := true
		for i := 0; i < n; i++ {
			if pos >= len(s) {
				ok = false
				break
			}
			r, w := utf8.DecodeRuneInString(s[pos:])
			if r > 0xFF {
				ok = false
				break
			}
			raw = append(raw, byte(r))
			pos += w
		}
		if !ok {
			continue
		}
		if email := string(raw); emailRx.MatchString(email) {
			if _, dup := out[id]; !dup {
				out[id] = email
			}
		}
	}
	return out
}

// ---------- sessions ----------

type Session struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Cwd   string `json:"cwd"`
	Last  int64  `json:"last"` // unix ms
}

type Account struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Short   string   `json:"short"`
	Count   int      `json:"count"`
	Current bool     `json:"current"`
	Orgs    []string `json:"orgs"`
}

type srcFile struct {
	path  string
	mtime time.Time
}

// newestFiles maps session id -> newest file across the account's org folders.
func newestFiles(root, acct string) map[string]srcFile {
	m := map[string]srcFile{}
	for _, org := range orgsOf(root, acct) {
		dir := filepath.Join(root, acct, org)
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			sm := localRx.FindStringSubmatch(e.Name())
			if sm == nil || e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if cur, ok := m[sm[1]]; !ok || info.ModTime().After(cur.mtime) {
				m[sm[1]] = srcFile{filepath.Join(dir, e.Name()), info.ModTime()}
			}
		}
	}
	return m
}

func (a *App) Accounts(root string) ([]Account, string) {
	cur := CurrentAccount(root)
	names := a.ReadNames()
	ids := guidDirs(root)
	if cur != "" && guidRx.MatchString(cur) {
		found := false
		for _, id := range ids {
			if id == cur {
				found = true
			}
		}
		if !found {
			ids = append(ids, cur)
		}
	}
	out := make([]Account, 0, len(ids))
	for _, id := range ids {
		out = append(out, Account{
			ID: id, Name: names[id], Short: id[:8],
			Count: len(newestFiles(root, id)), Current: id == cur, Orgs: orgsOf(root, id),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Current != out[j].Current {
			return out[i].Current
		}
		return out[i].ID < out[j].ID
	})
	return out, cur
}

func (a *App) Sessions(root, acct string) []Session {
	files := newestFiles(root, acct)
	out := make([]Session, 0, len(files))
	for id, f := range files {
		s := Session{ID: id, Last: f.mtime.UnixMilli()}
		if b, err := os.ReadFile(f.path); err == nil {
			var j struct {
				Title          string  `json:"title"`
				Cwd            string  `json:"cwd"`
				LastActivityAt float64 `json:"lastActivityAt"`
			}
			if json.Unmarshal(b, &j) == nil {
				s.Title, s.Cwd = j.Title, j.Cwd
				if j.LastActivityAt > 0 {
					s.Last = int64(j.LastActivityAt)
				}
			}
		}
		if s.Title == "" {
			s.Title = "(untitled)"
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	return out
}

// ---------- backup / trash ----------

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func copyFile(src, dst string, keepTime bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if keepTime {
		return os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(t, 0o755)
		}
		return copyFile(p, t, true)
	})
}

func treeSig(dir string) (n int, size int64, err error) {
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() {
			info, e := d.Info()
			if e != nil {
				return e
			}
			n++
			size += info.Size()
		}
		return nil
	})
	return
}

// moveToTrash moves src into the trash; falls back to verified copy + remove across volumes.
func (a *App) moveToTrash(src, name string) (string, error) {
	if err := os.MkdirAll(a.TrashDir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Join(a.TrashDir, a.TrashPrefix+name)
	dest := base
	for i := 2; exists(dest); i++ {
		dest = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(src, dest); err == nil {
		return dest, nil
	}
	st, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		if err := copyTree(src, dest); err != nil {
			return "", err
		}
		n1, s1, e1 := treeSig(src)
		n2, s2, e2 := treeSig(dest)
		if e1 != nil || e2 != nil || n1 != n2 || s1 != s2 {
			return "", errors.New("could not verify the copy in the trash")
		}
		return dest, os.RemoveAll(src)
	}
	if err := copyFile(src, dest, true); err != nil {
		return "", err
	}
	s2, err := os.Stat(dest)
	if err != nil || s2.Size() != st.Size() {
		return "", errors.New("could not verify the copy in the trash")
	}
	return dest, os.Remove(src)
}

// TrimBackups moves backup day folders older than 3 days to the trash.
func (a *App) TrimBackups() {
	dir := filepath.Join(a.ConfigDir, "backup")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	limit := a.now().AddDate(0, 0, -3).Format("20060102")
	for _, e := range ents {
		if e.IsDir() && len(e.Name()) == 8 && e.Name() < limit {
			if to, err := a.moveToTrash(filepath.Join(dir, e.Name()), "backup-"+e.Name()); err != nil {
				a.Logf("backup trim failed %s: %v", e.Name(), err)
			} else {
				a.Logf("backup %s -> %s", e.Name(), to)
			}
		}
	}
}

// ---------- account delete ----------

func (a *App) DeleteAccount(root, id string) (string, error) {
	if !guidRx.MatchString(id) {
		return "", errors.New("invalid account id")
	}
	if err := a.validRoot(root); err != nil {
		return "", err
	}
	if id == CurrentAccount(root) {
		return "", errors.New("the logged-in account cannot be deleted")
	}
	if !a.moveMu.TryLock() {
		return "", ErrBusy
	}
	defer a.moveMu.Unlock()
	dir := filepath.Join(root, id)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", errors.New("account folder not found")
	}
	to, err := a.moveToTrash(dir, id+"-"+a.now().Format("20060102-150405"))
	if err != nil {
		a.Logf("account delete failed %s: %v", id, err)
		return "", err
	}
	names := a.ReadNames()
	if _, ok := names[id]; ok {
		delete(names, id)
		_ = a.SaveNames(names)
	}
	a.Logf("account delete %s -> %s", id, to)
	return to, nil
}

func (a *App) Rename(id, name string) error {
	if !guidRx.MatchString(id) {
		return errors.New("invalid account id")
	}
	names := a.ReadNames()
	name = strings.TrimSpace(name)
	if name == "" {
		delete(names, id)
	} else {
		names[id] = name
	}
	return a.SaveNames(names)
}
