package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Backup file names: <local_ID.json | deleted_ID>.<HHMMSS>.<removed|replaced|undeleted|restoredover>[.N]
var backupRx = regexp.MustCompile(`^(?:local_([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.json|deleted_([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}))\.(\d{6})\.(removed|replaced|undeleted|restoredover)(?:\.\d+)?$`)
var dayRx = regexp.MustCompile(`^\d{8}$`)
var pairRx = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{8}$`)

type BackupEntry struct {
	Ref   string `json:"ref"`  // <acct8>-<org8>/<file>
	Kind  string `json:"kind"` // local | tombstone
	ID    string `json:"id"`
	Why   string `json:"why"`
	Acct8 string `json:"acct8"`
	Org8  string `json:"org8"`
	Title string `json:"title"`
	Last  int64  `json:"last"`
	Path  string `json:"path"`
}

type RunInfo struct {
	Key     string         `json:"key"` // <yyyymmdd>/<HHMMSS>
	Time    string         `json:"time"`
	Counts  map[string]int `json:"counts"`
	Entries []BackupEntry  `json:"entries"`
}

func fmtKey(day, hms string) string {
	t, err := time.ParseInLocation("20060102150405", day+hms, time.Local)
	if err != nil {
		return day + " " + hms
	}
	return t.Format("2006-01-02 15:04:05")
}

// ListRuns groups the backup folder into runs (one run = one day + HHMMSS), newest first.
func (a *App) ListRuns() []RunInfo {
	base := filepath.Join(a.ConfigDir, "backup")
	runs := map[string]*RunInfo{}
	days, _ := os.ReadDir(base)
	for _, d := range days {
		if !d.IsDir() || !dayRx.MatchString(d.Name()) {
			continue
		}
		pairs, _ := os.ReadDir(filepath.Join(base, d.Name()))
		for _, p := range pairs {
			if !p.IsDir() || !pairRx.MatchString(p.Name()) {
				continue
			}
			files, _ := os.ReadDir(filepath.Join(base, d.Name(), p.Name()))
			for _, f := range files {
				m := backupRx.FindStringSubmatch(f.Name())
				if m == nil || f.IsDir() {
					continue
				}
				key := d.Name() + "/" + m[3]
				ri := runs[key]
				if ri == nil {
					ri = &RunInfo{Key: key, Time: fmtKey(d.Name(), m[3]), Counts: map[string]int{}, Entries: []BackupEntry{}}
					runs[key] = ri
				}
				e := BackupEntry{Ref: p.Name() + "/" + f.Name(), Why: m[4], Acct8: p.Name()[:8], Org8: p.Name()[9:],
					Path: filepath.Join(base, d.Name(), p.Name(), f.Name())}
				if m[1] != "" {
					e.Kind, e.ID = "local", m[1]
					if c, _, err := a.readCopy(e.Path, ""); err == nil {
						e.Title, e.Last = c.Title, c.Last
					}
				} else {
					e.Kind, e.ID = "tombstone", m[2]
				}
				ri.Entries = append(ri.Entries, e)
				ri.Counts[e.Why]++
			}
		}
	}
	out := make([]RunInfo, 0, len(runs))
	for _, r := range runs {
		sort.Slice(r.Entries, func(i, j int) bool { return r.Entries[i].Ref < r.Entries[j].Ref })
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key > out[j].Key })
	return out
}

func findRun(a *App, key string) (RunInfo, bool) {
	for _, r := range a.ListRuns() {
		if r.Key == key {
			return r, true
		}
	}
	return RunInfo{}, false
}

type RestoreItem struct {
	Ref          string `json:"ref"`
	ID           string `json:"id"`
	Why          string `json:"why"`
	Title        string `json:"title"`
	Status       string `json:"status"` // restore | same | conflict | live | skip
	Reason       string `json:"reason"`
	Backup       *Copy  `json:"backup"`
	Live         *Copy  `json:"live"`
	BackupNewer  bool   `json:"backupNewer"`
	CanOverwrite bool   `json:"canOverwrite"`
	Tomb         bool   `json:"tomb"` // a deleted_ tombstone will be moved to the trash

	dir, livePath, tombPath, acct string
	raw                           []byte
	bmtime                        time.Time
}

func prefixDir(parent, prefix string) (string, bool) {
	var hit []string
	for _, d := range guidDirs(parent) {
		if strings.HasPrefix(d, prefix) {
			hit = append(hit, d)
		}
	}
	if len(hit) == 1 {
		return hit[0], true
	}
	return "", false
}

func (a *App) restoreItems(root, key string) ([]RestoreItem, error) {
	run, ok := findRun(a, key)
	if !ok {
		return nil, errors.New("no such backup run")
	}
	mf := readManifest(a, key)
	cur := CurrentAccount(root)
	now := a.now()
	var out []RestoreItem
	for _, e := range run.Entries {
		it := RestoreItem{Ref: e.Ref, ID: e.ID, Why: e.Why, Title: e.Title}
		if e.Kind == "tombstone" || e.Why == "undeleted" {
			it.Status, it.Reason = "skip", "record of a removed deletion mark (nothing to restore)"
			out = append(out, it)
			continue
		}
		acct, ok1 := prefixDir(root, e.Acct8)
		org, ok2 := "", false
		if ok1 {
			org, ok2 = prefixDir(filepath.Join(root, acct), e.Org8)
		}
		if !ok1 || !ok2 {
			it.Status, it.Reason = "skip", "this session folder has no matching account/organization folder"
			out = append(out, it)
			continue
		}
		it.acct, it.dir = acct, filepath.Join(root, acct, org)
		it.livePath = filepath.Join(it.dir, "local_"+e.ID+".json")
		it.tombPath = filepath.Join(it.dir, "deleted_"+e.ID)
		bc, raw, err := a.readCopy(e.Path, org)
		if err != nil || bc.Broken {
			it.Status, it.Reason = "skip", "backup file cannot be read"
			out = append(out, it)
			continue
		}
		it.Backup, it.raw = &bc, raw
		if st, err := os.Stat(e.Path); err == nil {
			it.bmtime = st.ModTime()
		}
		tomb := e.Why == "removed" && exists(it.tombPath)
		if !exists(it.livePath) {
			it.Status, it.Tomb = "restore", tomb
			out = append(out, it)
			continue
		}
		lc, lraw, _ := a.readCopy(it.livePath, org)
		it.Live = &lc
		protected := acct == cur && now.Sub(time.UnixMilli(lc.Mtime)) < liveWindow
		switch {
		case sha(lraw) == sha(raw):
			it.Status, it.Tomb = "same", tomb
		case (e.Why == "replaced" || e.Why == "restoredover") && mf.Wrote[it.livePath] == sha(lraw):
			if protected {
				it.Status, it.Reason = "live", errLive.Error()
			} else {
				it.Status = "restore"
			}
		default:
			it.Status = "conflict"
			it.BackupNewer = bc.Last > lc.Last
			it.CanOverwrite = it.BackupNewer && !protected
		}
		out = append(out, it)
	}
	return out, nil
}

// RestorePlan previews restoring a backup run.
func (a *App) RestorePlan(root, key string) ([]RestoreItem, error) {
	if err := a.validRoot(root); err != nil {
		return nil, err
	}
	items, err := a.restoreItems(root, key)
	if items == nil {
		items = []RestoreItem{}
	}
	return items, err
}

type RestoreResult struct {
	Restored int      `json:"restored"`
	Trashed  int      `json:"trashed"` // tombstones moved to the trash
	Imported int      `json:"imported"`
	Skipped  int      `json:"skipped"`
	Errors   []string `json:"errors"`
	Notes    []string `json:"notes"`
}

// Restore puts a backup run's files back. It never deletes: tombstones the run created go to the
// trash, a live file it replaces is backed up first, and a live file that differs is a conflict
// (imported as a new session by default; overwrite only if the backup is newer and the live file is not in use).
func (a *App) Restore(root, key string, resolve map[string]string) (RestoreResult, error) {
	res := RestoreResult{Errors: []string{}, Notes: []string{}}
	if err := a.validRoot(root); err != nil {
		return res, err
	}
	if !a.moveMu.TryLock() {
		return res, ErrBusy
	}
	defer a.moveMu.Unlock()
	items, err := a.restoreItems(root, key)
	if err != nil {
		return res, err
	}
	r := a.newRun("restore", root)
	if err := a.logStrict("[%s] start restore of run=%s root=%s items=%d resolve=%v", r.id, key, root, len(items), resolve); err != nil {
		return res, errors.New("stopped because move.log cannot be written: " + err.Error())
	}
	defer r.finish()

	trashTomb := func(it RestoreItem) {
		if !it.Tomb || !exists(it.tombPath) {
			return
		}
		to, err := a.moveToTrash(it.tombPath, "tombstone-"+it.acct[:8]+"-"+it.ID)
		if err != nil {
			res.Errors = append(res.Errors, it.ID[:8]+": could not move the deletion mark to the trash: "+err.Error())
			r.logf("error trash tombstone %s: %v", it.tombPath, err)
			return
		}
		res.Trashed++
		r.logf("tombstone %s -> trash %s", it.tombPath, to)
	}
	put := func(it RestoreItem, dest string, data []byte) bool {
		if exists(dest) {
			if _, err := r.backup(dest, it.acct, filepath.Base(it.dir), "restoredover"); err != nil {
				res.Errors = append(res.Errors, it.ID[:8]+": backup failed: "+err.Error())
				return false
			}
		}
		if err := r.write(dest, data, it.bmtime); err != nil {
			res.Errors = append(res.Errors, it.ID[:8]+": restore failed: "+err.Error())
			r.logf("error restore %s: %v", dest, err)
			return false
		}
		return true
	}
	for _, it := range items {
		label := fmt.Sprintf("%s (%s)", it.Title, it.ID[:8])
		switch it.Status {
		case "restore":
			if put(it, it.livePath, it.raw) {
				res.Restored++
				r.logf("restore %s cli=%s why=%s", it.livePath, it.Backup.Cli, it.Why)
				trashTomb(it)
			}
		case "same":
			res.Skipped++
			r.logf("restore same %s", it.livePath)
			trashTomb(it)
		case "conflict":
			switch resolve[it.Ref] {
			case "skip":
				res.Skipped++
				res.Notes = append(res.Notes, "Skipped: "+label+" - conflict, skipped by choice")
				r.logf("restore skip %s conflict by user", it.livePath)
			case "overwrite":
				if !it.CanOverwrite {
					res.Skipped++
					res.Notes = append(res.Notes, "Overwrite refused: "+label+" - the backup is not newer, or the file is in use")
					r.logf("restore refuse overwrite %s", it.livePath)
					continue
				}
				if put(it, it.livePath, it.raw) {
					res.Restored++
					r.logf("restore overwrite %s cli=%s", it.livePath, it.Backup.Cli)
				}
			default:
				nid := newGUID()
				b, err := retarget(it.raw, it.ID, nid)
				if err != nil {
					res.Errors = append(res.Errors, it.ID[:8]+": could not convert to a new id")
					continue
				}
				dest := filepath.Join(it.dir, "local_"+nid+".json")
				if put(it, dest, b) {
					res.Imported++
					res.Notes = append(res.Notes, "Imported as a new session: "+label)
					r.logf("restore import %s as %s cli=%s", it.livePath, dest, it.Backup.Cli)
				}
			}
		default:
			res.Skipped++
			res.Notes = append(res.Notes, "Skipped: "+label+" - "+it.Reason)
			r.logf("restore skip %s status=%s reason=%s", it.Ref, it.Status, it.Reason)
		}
	}
	r.logf("result restored=%d trashed=%d imported=%d skipped=%d errors=%d run=%s", res.Restored, res.Trashed, res.Imported, res.Skipped, len(res.Errors), key)
	return res, nil
}
