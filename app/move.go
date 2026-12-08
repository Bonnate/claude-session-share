package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	liveWindow   = 10 * time.Minute // sessions modified this recently are in use: never touched
	recentWindow = 24 * time.Hour   // move-house mode: active this recently => needs a per-session tick
	importSuffix = " (imported)"
	// legacyImportSuffix is the Korean suffix earlier versions wrote. Session titles already on disk
	// carry it, so it must still be recognised as an earlier import.
	legacyImportSuffix = " (\uac00\uc838\uc634)"
)

var (
	cliRx   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	errLive = errors.New("in use (modified in the last 10 minutes)")
	ErrBusy = errors.New("another operation is running")
)

// ---------- session copies ----------

type Transcript struct {
	Exists bool   `json:"exists"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mtime  int64  `json:"mtime"` // unix ms
}

// Copy is one local_<id>.json in one org folder.
type Copy struct {
	Org        string     `json:"org"`
	Path       string     `json:"path"`
	Title      string     `json:"title"`
	Cwd        string     `json:"cwd"`
	Last       int64      `json:"last"`  // lastActivityAt (unix ms), mtime when absent
	Mtime      int64      `json:"mtime"` // file mtime (unix ms)
	Cli        string     `json:"cli"`   // cliSessionId
	Broken     bool       `json:"broken"`
	Transcript Transcript `json:"transcript"`
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func newGUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// transcript looks for ~/.claude/projects/<proj>/<cli>.jsonl (read-only).
func (a *App) transcript(cli string) Transcript {
	var t Transcript
	if a.Home == "" || !cliRx.MatchString(cli) {
		return t
	}
	base := filepath.Join(a.Home, ".claude", "projects")
	ents, _ := os.ReadDir(base)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(base, e.Name(), cli+".jsonl")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if !t.Exists || st.ModTime().UnixMilli() > t.Mtime {
				t = Transcript{Exists: true, Path: p, Size: st.Size(), Mtime: st.ModTime().UnixMilli()}
			}
		}
	}
	return t
}

func (a *App) readCopy(path, org string) (Copy, []byte, error) {
	c := Copy{Org: org, Path: path}
	st, err := os.Stat(path)
	if err != nil {
		return c, nil, err
	}
	c.Mtime = st.ModTime().UnixMilli()
	c.Last = c.Mtime
	raw, err := os.ReadFile(path)
	if err != nil {
		c.Broken = true
		return c, nil, err
	}
	if !json.Valid(raw) {
		c.Broken, c.Title = true, "(unreadable)"
		return c, raw, errors.New("not json")
	}
	var j struct {
		Title string  `json:"title"`
		Cwd   string  `json:"cwd"`
		Cli   string  `json:"cliSessionId"`
		Last  float64 `json:"lastActivityAt"`
	}
	_ = json.Unmarshal(raw, &j)
	c.Title, c.Cwd, c.Cli = j.Title, j.Cwd, j.Cli
	if c.Title == "" {
		c.Title = "(untitled)"
	}
	if j.Last > 0 {
		c.Last = int64(j.Last)
	}
	c.Transcript = a.transcript(c.Cli)
	return c, raw, nil
}

// copiesOf returns every org copy of a session in an account.
func (a *App) copiesOf(root, acct, id string) []Copy {
	var out []Copy
	for _, org := range orgsOf(root, acct) {
		p := filepath.Join(root, acct, org, "local_"+id+".json")
		if !exists(p) {
			continue
		}
		c, _, _ := a.readCopy(p, org)
		out = append(out, c)
	}
	return out
}

func newestCopy(cs []Copy) Copy {
	best := cs[0]
	for _, c := range cs[1:] {
		if c.Last > best.Last || (c.Last == best.Last && c.Mtime > best.Mtime) {
			best = c
		}
	}
	return best
}

func maxLast(cs []Copy) int64 {
	var m int64
	for _, c := range cs {
		if c.Last > m {
			m = c.Last
		}
	}
	return m
}

func sameCopy(a, b Copy) bool { return !a.Broken && !b.Broken && a.Cli == b.Cli && a.Last == b.Last }

func allSame(cs []Copy, src Copy) bool {
	for _, c := range cs {
		if !sameCopy(c, src) {
			return false
		}
	}
	return true
}

// isLive: acct is the logged-in account and a copy of the session was modified in the last 10 minutes.
func (a *App) isLive(root, acct, id string) bool {
	if acct == "" || acct != CurrentAccount(root) {
		return false
	}
	now := a.now()
	for _, c := range a.copiesOf(root, acct, id) {
		if now.Sub(time.UnixMilli(c.Mtime)) < liveWindow {
			return true
		}
	}
	return false
}

func (a *App) recentlyActive(cs []Copy) bool {
	now := a.now()
	for _, c := range cs {
		for _, ms := range []int64{c.Last, c.Mtime} {
			d := now.Sub(time.UnixMilli(ms))
			if d < recentWindow && d > -recentWindow {
				return true
			}
		}
	}
	return false
}

// retarget rewrites a session json for a new id: sessionId, title suffix.
func retarget(raw []byte, oldID, newID string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	var title string
	if v, ok := m["title"]; ok {
		_ = json.Unmarshal(v, &title)
	}
	if title == "" {
		title = "(untitled)"
	}
	tb, _ := json.Marshal(title + importSuffix)
	m["title"] = tb
	if _, ok := m["sessionId"]; ok {
		sb, _ := json.Marshal("local_" + newID)
		m["sessionId"] = sb
	}
	return json.Marshal(m)
}

func hasImportSuffix(title string) bool {
	return strings.HasSuffix(title, importSuffix) || strings.HasSuffix(title, legacyImportSuffix)
}

// findImported finds a session in To that is an earlier "(imported)" import of src.
func (a *App) findImported(root, to string, src Copy) string {
	if src.Cli == "" {
		return ""
	}
	for id, f := range newestFiles(root, to) {
		c, _, err := a.readCopy(f.path, "")
		if err == nil && hasImportSuffix(c.Title) && c.Cli == src.Cli && c.Last == src.Last {
			return id
		}
	}
	return ""
}

// ---------- run: log, backup, manifest ----------

type moveRun struct {
	a     *App
	id    string
	kind  string
	stamp time.Time
	root  string
	wrote map[string]string // dest path -> sha of what this run wrote
	n     int               // backups made
}

func (a *App) newRun(kind, root string) *moveRun {
	st := a.now()
	return &moveRun{a: a, kind: kind, stamp: st, root: root, wrote: map[string]string{}, id: kind + "-" + st.Format("150405")}
}

func (r *moveRun) logf(format string, args ...any) { r.a.Logf("["+r.id+"] "+format, args...) }

func (r *moveRun) key() string { return r.stamp.Format("20060102") + "/" + r.stamp.Format("150405") }

func (r *moveRun) backup(path, acct, org, why string) (string, error) {
	dir := filepath.Join(r.a.ConfigDir, "backup", r.stamp.Format("20060102"), acct[:8]+"-"+org[:8])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s.%s.%s", filepath.Base(path), r.stamp.Format("150405"), why)
	dest := filepath.Join(dir, base)
	for i := 2; exists(dest); i++ {
		dest = filepath.Join(dir, fmt.Sprintf("%s.%d", base, i))
	}
	if err := copyFile(path, dest, true); err != nil {
		return "", err
	}
	r.n++
	r.logf("backup %s -> %s why=%s", path, dest, why)
	return dest, nil
}

// write puts data at dest (tmp + rename) with the given mtime and remembers its hash.
func (r *moveRun) write(dest string, data []byte, mt time.Time) error {
	tmp := dest + ".share-tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chtimes(tmp, mt, mt); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	r.wrote[dest] = sha(data)
	return nil
}

type manifest struct {
	Run   string            `json:"run"`
	Kind  string            `json:"kind"`
	Root  string            `json:"root"`
	Wrote map[string]string `json:"wrote"`
}

func manifestPath(a *App, key string) string {
	return filepath.Join(a.ConfigDir, "backup", filepath.FromSlash(key)+".run.json")
}

func (r *moveRun) finish() {
	if len(r.wrote) == 0 && r.n == 0 {
		return
	}
	p := manifestPath(r.a, r.key())
	m := manifest{Wrote: map[string]string{}}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &m)
		if m.Wrote == nil {
			m.Wrote = map[string]string{}
		}
	}
	m.Run, m.Kind, m.Root = r.id, r.kind, r.root
	for k, v := range r.wrote {
		m.Wrote[k] = v
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p+".tmp", b, 0o644); err == nil {
		_ = os.Rename(p+".tmp", p)
	}
}

func readManifest(a *App, key string) manifest {
	m := manifest{Wrote: map[string]string{}}
	if b, err := os.ReadFile(manifestPath(a, key)); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	if m.Wrote == nil {
		m.Wrote = map[string]string{}
	}
	return m
}

// ---------- plan ----------

type MoveReq struct {
	Root       string            `json:"root"`
	From       string            `json:"from"`
	To         string            `json:"to"`
	IDs        []string          `json:"ids"`
	RemoveFrom bool              `json:"removeFrom"`
	ClearTo    bool              `json:"clearTo"`
	Resolve    map[string]string `json:"resolve"`  // id -> new | overwrite | skip (default new)
	Confirm    *int              `json:"confirm"`  // move house: typed number of sessions being removed
	Force24h   []string          `json:"force24h"` // move house: To sessions active <24h that are ticked individually
	KeepTo     []string          `json:"keepTo"`   // move house: To sessions kept besides IDs (CLI: ones this tool moved out of From earlier)
}

type PlanItem struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Status       string `json:"status"` // new | same | conflict | imported | missing
	From         *Copy  `json:"from"`
	To           []Copy `json:"to"`
	FromNewer    bool   `json:"fromNewer"`
	CanOverwrite bool   `json:"canOverwrite"`
	FromLive     bool   `json:"fromLive"`
	ToLive       bool   `json:"toLive"`
	NewID        string `json:"newId"`
}

type ClearItem struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Last     int64    `json:"last"`
	Cli      string   `json:"cli"`
	Orgs     []string `json:"orgs"`
	Active24 bool     `json:"active24h"`
	Live     bool     `json:"live"`
	Action   string   `json:"action"` // remove | recent (needs tick) | live (protected)
}

type Plan struct {
	Items []PlanItem  `json:"items"`
	Clear []ClearItem `json:"clear"`
}

func (a *App) checkMoveReq(req MoveReq) error {
	if req.From == req.To {
		return errors.New("From and To are the same")
	}
	if !guidRx.MatchString(req.From) || !guidRx.MatchString(req.To) {
		return errors.New("invalid account id")
	}
	return a.validRoot(req.Root)
}

func (a *App) classify(root, from, to, id string) PlanItem {
	it := PlanItem{ID: id, Status: "missing", Title: id[:8]}
	fc := a.copiesOf(root, from, id)
	if len(fc) == 0 {
		return it
	}
	src := newestCopy(fc)
	it.From, it.Title = &src, src.Title
	it.To = a.copiesOf(root, to, id)
	it.FromLive = a.isLive(root, from, id)
	it.ToLive = a.isLive(root, to, id)
	switch {
	case len(it.To) == 0:
		it.Status = "new"
	case allSame(it.To, src):
		it.Status = "same"
	default:
		it.Status = "conflict"
		if nid := a.findImported(root, to, src); nid != "" {
			it.Status, it.NewID = "imported", nid
		}
		it.FromNewer = src.Last > maxLast(it.To)
		it.CanOverwrite = it.Status == "conflict" && it.FromNewer && !it.ToLive
	}
	return it
}

// clearPlan lists the To sessions move house would remove. Live ones are protected; ones active in the
// last 24 h stay unless ticked in force.
func (a *App) clearPlan(root, to string, picked map[string]bool, force map[string]bool) []ClearItem {
	out := []ClearItem{} // never nil: JSON must be [] not null
	for id := range newestFiles(root, to) {
		if picked[id] {
			continue
		}
		cs := a.copiesOf(root, to, id)
		if len(cs) == 0 {
			continue
		}
		n := newestCopy(cs)
		it := ClearItem{ID: id, Title: n.Title, Last: n.Last, Cli: n.Cli, Active24: a.recentlyActive(cs), Live: a.isLive(root, to, id), Action: "remove"}
		for _, c := range cs {
			it.Orgs = append(it.Orgs, c.Org)
		}
		switch {
		case it.Live:
			it.Action = "live"
		case it.Active24 && !force[id]:
			it.Action = "recent"
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	return out
}

// keepSet: To sessions move house never clears = the picked ids plus KeepTo.
func keepSet(req MoveReq) map[string]bool {
	k := setOf(req.IDs)
	for _, id := range req.KeepTo {
		k[id] = true
	}
	return k
}

func setOf(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func (a *App) Plan(req MoveReq) (Plan, error) {
	p := Plan{Items: []PlanItem{}, Clear: []ClearItem{}}
	if err := a.checkMoveReq(req); err != nil {
		return p, err
	}
	for _, id := range req.IDs {
		if !guidRx.MatchString(id) {
			continue
		}
		p.Items = append(p.Items, a.classify(req.Root, req.From, req.To, id))
	}
	if req.ClearTo {
		p.Clear = a.clearPlan(req.Root, req.To, keepSet(req), setOf(req.Force24h))
	}
	return p, nil
}

// ---------- move ----------

type Imported struct {
	From string `json:"from"`
	New  string `json:"new"`
}

type MoveResult struct {
	Moved   int `json:"moved"`
	Skipped int `json:"skipped"`
	Removed int `json:"removed"`
	Cleared int `json:"cleared"`
	// ClearedRecent: of Cleared, sessions active in the last 24 h (removed because Force24h named them)
	ClearedRecent int        `json:"clearedRecent"`
	Errors        []string   `json:"errors"`
	Notes         []string   `json:"notes"` // skips with reasons (not failures)
	Imported      []Imported `json:"imported"`
	Run           string     `json:"run"`
}

// Move copies the picked sessions From -> To.
//
//   - A session id already in To with a different cliSessionId / lastActivityAt is a conflict: never
//     merged or overwritten by default; imported under a new id (title + " (imported)"). Overwrite only
//     when Resolve[id]=="overwrite", From is newer and the To copy is not live; then every To org copy is replaced.
//   - Nothing is tombstoned/overwritten/removed in the logged-in account when its json changed in the last 10 min.
//   - RemoveFrom removes the From copy only after every To org holds a copy with the same cliSessionId.
//   - ClearTo (move house) needs Confirm == number of sessions removed; <24h-active ones need Force24h.
func (a *App) Move(req MoveReq) (MoveResult, error) {
	res := MoveResult{Errors: []string{}, Notes: []string{}, Imported: []Imported{}}
	if err := a.checkMoveReq(req); err != nil {
		return res, err
	}
	root, from, to := req.Root, req.From, req.To
	if !a.moveMu.TryLock() {
		return res, ErrBusy
	}
	defer a.moveMu.Unlock()
	a.TrimBackups()

	fOrgs := orgsOf(root, from)
	if len(fOrgs) == 0 {
		return res, errors.New("the From account has no session folder")
	}
	picked := keepSet(req)
	var clearList []ClearItem
	var removable []ClearItem
	if req.ClearTo {
		clearList = a.clearPlan(root, to, picked, setOf(req.Force24h))
		for _, c := range clearList {
			if c.Action == "remove" {
				removable = append(removable, c)
			}
		}
		if req.Confirm == nil || *req.Confirm != len(removable) {
			return res, fmt.Errorf("move house: the confirmation number does not match (sessions to be removed: %d) - nothing was changed", len(removable))
		}
	}

	r := a.newRun("move", root)
	res.Run = r.key()
	if err := a.logStrict("[%s] start root=%s from=%s to=%s current=%s ids=%s removeFrom=%t clearTo=%t confirm=%v force24h=%d resolve=%v",
		r.id, root, from, to, CurrentAccount(root), strings.Join(req.IDs, ","), req.RemoveFrom, req.ClearTo, req.Confirm != nil, len(req.Force24h), req.Resolve); err != nil {
		return res, errors.New("stopped because move.log cannot be written: " + err.Error())
	}
	defer r.finish()

	tOrgs := orgsOf(root, to)
	if len(tOrgs) == 0 {
		d := filepath.Join(root, to, fOrgs[0])
		if err := os.MkdirAll(d, 0o755); err != nil {
			r.logf("result error: %v", err)
			return res, err
		}
		r.logf("mkdir %s", d)
		tOrgs = []string{fOrgs[0]}
	}

	blocked := false // an error or refusal in a picked session: do not clear To
	for _, id := range req.IDs {
		if !guidRx.MatchString(id) {
			res.Errors = append(res.Errors, id+": invalid id")
			r.logf("error id=%q invalid", id)
			blocked = true
			continue
		}
		if a.moveRow(r, req, id, fOrgs, tOrgs, &res) {
			blocked = true
		}
	}

	if req.ClearTo {
		switch {
		case blocked || res.Moved+res.Skipped == 0:
			res.Errors = append(res.Errors, "move house: a copy failed, so skipped emptying To")
			r.logf("clear skipped: copy failed or refused")
		default:
			for _, c := range clearList {
				if c.Action != "remove" {
					why := "active in the last 24 hours and not ticked"
					if c.Action == "live" {
						why = errLive.Error()
					}
					res.Notes = append(res.Notes, fmt.Sprintf("Kept in To: %s (%s) - %s", c.Title, c.ID[:8], why))
					r.logf("skip clear id=%s title=%q cli=%s reason=%s", c.ID, c.Title, c.Cli, why)
					continue
				}
				done := false
				for _, org := range orgsOf(root, to) {
					if !exists(filepath.Join(root, to, org, "local_"+c.ID+".json")) {
						continue
					}
					err := a.removeSession(r, root, to, org, c.ID, "cleared")
					switch {
					case errors.Is(err, errLive):
						res.Notes = append(res.Notes, fmt.Sprintf("Kept in To: %s (%s) - %s", c.Title, c.ID[:8], err))
					case err != nil:
						res.Errors = append(res.Errors, c.ID[:8]+": move house "+err.Error())
					default:
						done = true
					}
				}
				if done {
					res.Cleared++
					if c.Active24 {
						res.ClearedRecent++
					}
				}
			}
		}
	}
	r.logf("result moved=%d skipped=%d removed=%d cleared=%d clearedRecent=%d imported=%d notes=%d errors=%d clear=%t keepTo=%d %s -> %s", res.Moved, res.Skipped, res.Removed, res.Cleared, res.ClearedRecent, len(res.Imported), len(res.Notes), len(res.Errors), req.ClearTo, len(req.KeepTo), from, to)
	for _, e := range res.Errors {
		r.logf("result error: %s", e)
	}
	for _, n := range res.Notes {
		r.logf("result note: %s", n)
	}
	return res, nil
}

// moveRow handles one picked id; returns true if the row failed or was refused.
func (a *App) moveRow(r *moveRun, req MoveReq, id string, fOrgs, tOrgs []string, res *MoveResult) (blocked bool) {
	root, from, to := req.Root, req.From, req.To
	short := id[:8]
	fail := func(format string, args ...any) bool {
		msg := short + ": " + fmt.Sprintf(format, args...)
		res.Errors = append(res.Errors, msg)
		r.logf("error id=%s %s", id, msg)
		return true
	}
	fc := a.copiesOf(root, from, id)
	if len(fc) == 0 {
		return fail("not found in From")
	}
	src := newestCopy(fc)
	raw, err := os.ReadFile(src.Path)
	if err != nil || src.Broken || !json.Valid(raw) {
		return fail("unreadable file")
	}
	r.logf("pick id=%s title=%q from=%s cli=%s last=%d transcript=%t", id, src.Title, src.Path, src.Cli, src.Last, src.Transcript.Exists)

	targetID, content, overwrite := id, raw, false
	tc := a.copiesOf(root, to, id)
	if len(tc) > 0 && !allSame(tc, src) {
		if nid := a.findImported(root, to, src); nid != "" {
			targetID = nid
			content, _ = retarget(raw, id, nid)
			r.logf("conflict id=%s already imported as %s", id, nid)
		} else {
			choice := req.Resolve[id]
			r.logf("conflict id=%s from_cli=%s from_last=%d to_copies=%d to_last=%d choice=%q", id, src.Cli, src.Last, len(tc), maxLast(tc), choice)
			for _, c := range tc {
				r.logf("conflict to-copy %s cli=%s last=%d transcript=%t", c.Path, c.Cli, c.Last, c.Transcript.Exists)
			}
			switch choice {
			case "skip":
				res.Notes = append(res.Notes, fmt.Sprintf("Skipped: %s (%s) - conflict, skipped by choice", src.Title, short))
				r.logf("skip id=%s conflict skipped by user", id)
				return false
			case "stale":
				// To already holds this conversation (same cliSessionId) at the same age or newer in every org:
				// nothing to copy. In RemoveFrom mode the older From copy is a stale duplicate and is removed.
				if !coversSrc(tc, tOrgs, src) {
					res.Notes = append(res.Notes, fmt.Sprintf("Skipped: %s (%s) - conflict, the To copy is a different conversation", src.Title, short))
					r.logf("skip id=%s stale check failed (cli differs or a To org lacks the copy)", id)
					return false
				}
				res.Skipped++
				r.logf("stale id=%s: every To org holds cli=%s with last>=%d", id, src.Cli, src.Last)
				if req.RemoveFrom {
					a.removeFromCopies(r, req, id, src, fOrgs, res)
				}
				return false
			case "overwrite":
				switch {
				case a.isLive(root, to, id):
					res.Notes = append(res.Notes, fmt.Sprintf("Overwrite refused: %s (%s) - the To copy is %s", src.Title, short, errLive))
					r.logf("refuse overwrite id=%s: to live", id)
					return true
				case src.Last <= maxLast(tc):
					res.Notes = append(res.Notes, fmt.Sprintf("Overwrite refused: %s (%s) - From is not newer", src.Title, short))
					r.logf("refuse overwrite id=%s: from not newer", id)
					return true
				}
				overwrite = true
			default:
				nid := newGUID()
				for exists(filepath.Join(root, to, tOrgs[0], "deleted_"+nid)) {
					nid = newGUID()
				}
				b, err := retarget(raw, id, nid)
				if err != nil {
					return fail("could not convert to a new id: %v", err)
				}
				targetID, content = nid, b
				res.Imported = append(res.Imported, Imported{From: id, New: nid})
				r.logf("import id=%s as new id=%s title+=%q", id, nid, importSuffix)
			}
		}
	}

	wrote, satisfied, rowErr := 0, 0, false
	name := "local_" + targetID + ".json"
	for _, org := range tOrgs {
		dir := filepath.Join(root, to, org)
		dest := filepath.Join(dir, name)
		tomb := filepath.Join(dir, "deleted_"+targetID)
		if exists(tomb) {
			bk, err := r.backup(tomb, to, org, "undeleted")
			if err != nil {
				fail("backup failed: %v", err)
				rowErr = true
				continue
			}
			if err := os.Remove(tomb); err != nil {
				fail("could not remove the deletion mark: %v", err)
				rowErr = true
				continue
			}
			r.logf("untombstone %s backup=%s", tomb, bk)
		}
		if exists(dest) {
			c, _, _ := a.readCopy(dest, org)
			if !overwrite && sameCopy(c, src) {
				satisfied++
				r.logf("keep %s (already same cli=%s)", dest, c.Cli)
				continue
			}
			if !overwrite {
				fail("org %s holds a different copy; not overwritten", org[:8])
				rowErr = true
				continue
			}
			if _, err := r.backup(dest, to, org, "replaced"); err != nil {
				fail("backup failed: %v", err)
				rowErr = true
				continue
			}
			r.logf("replace %s old_cli=%s new_cli=%s", dest, c.Cli, src.Cli)
		}
		if err := r.write(dest, content, time.UnixMilli(src.Mtime)); err != nil {
			fail("copy failed: %v", err)
			rowErr = true
			continue
		}
		r.logf("copy %s -> %s cli=%s", src.Path, dest, src.Cli)
		wrote++
	}

	verified := !rowErr
	for _, org := range tOrgs {
		dest := filepath.Join(root, to, org, name)
		c, _, err := a.readCopy(dest, org)
		if err != nil || c.Cli != src.Cli {
			verified = false
			r.logf("verify FAIL %s cli=%q want=%q err=%v", dest, c.Cli, src.Cli, err)
		}
	}
	r.logf("verify id=%s target=%s ok=%t orgs=%d wrote=%d kept=%d", id, targetID, verified, len(tOrgs), wrote, satisfied)
	if wrote > 0 {
		res.Moved++
	} else if satisfied > 0 {
		res.Skipped++
	}

	if req.RemoveFrom {
		if !verified {
			res.Notes = append(res.Notes, fmt.Sprintf("Kept in From: %s (%s) - could not verify the To copy", src.Title, short))
			r.logf("keep from id=%s: to verification failed", id)
		} else {
			a.removeFromCopies(r, req, id, src, fOrgs, res)
		}
	}
	return rowErr
}

// coversSrc: every To org holds a readable copy with src's cliSessionId that is the same age or newer.
func coversSrc(tc []Copy, tOrgs []string, src Copy) bool {
	if src.Cli == "" || len(tOrgs) == 0 {
		return false
	}
	for _, org := range tOrgs {
		found := false
		for _, c := range tc {
			if c.Org == org {
				found = true
				if c.Broken || c.Cli != src.Cli || c.Last < src.Last {
					return false
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// removeFromCopies removes every From org copy (backup + tombstone) unless the session is live in From.
// Callers have already established that To holds the conversation.
func (a *App) removeFromCopies(r *moveRun, req MoveReq, id string, src Copy, fOrgs []string, res *MoveResult) {
	root, from, short := req.Root, req.From, id[:8]
	if a.isLive(root, from, id) {
		res.Notes = append(res.Notes, fmt.Sprintf("Kept in From: %s (%s) - %s", src.Title, short, errLive))
		r.logf("keep from id=%s: live", id)
		return
	}
	for _, org := range fOrgs {
		if !exists(filepath.Join(root, from, org, "local_"+id+".json")) {
			continue
		}
		if err := a.removeSession(r, root, from, org, id, "moved"); err != nil {
			res.Errors = append(res.Errors, short+": "+err.Error())
			continue
		}
		res.Removed++
	}
}

// removeSession backs up local_<id>.json, removes it and writes a deleted_<id> tombstone.
// Refused (errLive) for the logged-in account's session modified in the last 10 minutes.
// why is "moved" (RemoveFrom: the session lives on in To) or "cleared" (move house emptied To); the log line
// records it with the tombstone's timestamp so the CLI can later tell its own tombstones from the app's.
func (a *App) removeSession(r *moveRun, root, acct, org, id, why string) error {
	if a.isLive(root, acct, id) {
		r.logf("refuse remove %s/%s id=%s: live", acct, org, id)
		return errLive
	}
	dir := filepath.Join(root, acct, org)
	p := filepath.Join(dir, "local_"+id+".json")
	c, _, _ := a.readCopy(p, org)
	if _, err := r.backup(p, acct, org, "removed"); err != nil {
		return errors.New("backup failed: " + err.Error())
	}
	if err := os.Remove(p); err != nil {
		return errors.New("delete failed: " + err.Error())
	}
	tomb := filepath.Join(dir, "deleted_"+id)
	ts := strconv.FormatInt(a.now().UnixMilli(), 10)
	if err := os.WriteFile(tomb, []byte(ts), 0o644); err != nil {
		return errors.New("could not write the deletion mark: " + err.Error())
	}
	r.logf("remove %s cli=%s title=%q why=%s ts=%s tombstone=%s", p, c.Cli, c.Title, why, ts, tomb)
	return nil
}

// logStrict is Logf that reports failure; Move/Restore refuse to run when the log cannot be written.
func (a *App) logStrict(format string, args ...any) error {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	if err := os.MkdirAll(a.ConfigDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(a.ConfigDir, "move.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s  %s\n", a.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...)); err != nil {
		return err
	}
	return f.Sync()
}
