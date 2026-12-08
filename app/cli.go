package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Headless mode for the account tray (no browser, no GUI):
//
//	ClaudeSessionMove.exe --cli copy --from <acctUuid> --to <acctUuid> [--remove-from]
//	                      [--on-conflict skip|newer] [--to-org <orgUuid>]
//	                      [--root <...\claude-code-sessions>] [--config <tool data dir>] --out <result.json>
//
// Copies ALL of From's sessions to To through App.Move.
//
//   - --on-conflict skip (default): a session id To already holds with other content is left alone.
//   - --on-conflict newer: when From's copy is newer (lastActivityAt) and To's is not live, every To org copy
//     is overwritten (Move's overwrite path, with backups). When To already holds the same conversation
//     (same cliSessionId) at the same age or newer in every org, nothing is copied ("stale"); with
//     --remove-from that older From copy is then removed (backup + tombstone). Different cliSessionIds are
//     never removed from From.
//
// A second run changes nothing (moved=0, removed=0; sessions already up to date count as skipped).
// Ids that To has deleted (deleted_<id> tombstone in a To org) are left alone instead of being resurrected,
// except tombstones this tool wrote itself when it moved the session out of To (--remove-from), as recorded
// in move.log with the tombstone's timestamp: those sessions follow the user back.
// --remove-from maps to MoveReq.RemoveFrom with Move's safety rules unchanged.
// To must already have an org folder, or --to-org names the one to create (only To\<orgUuid>, only then):
// no org id is guessed (Move's GUI fallback would reuse From's org, which To may not belong to).
// The exe is a windowsgui build, so the result goes to --out as JSON, not to stdout.
//
//	ClaudeSessionMove.exe --cli plan (same flags as copy) --out <plan.json>
//
// Read-only: what copy would do per session (action + reason). Writes only the --out file (no move.log,
// no folders, no backups). With --clear-to it also lists the To sessions the clear would remove.
//
// --clear-to (move house, needs --remove-from): after a successful copy To keeps only the sessions that came
// from From; every other To session is removed (backup + tombstone) through Move's ClearTo. The flag is the
// confirmation (Confirm is computed here) and sessions active in the last 24 h are included (Force24h),
// counted in clearedRecent. Kept in To besides From's current sessions: ones this tool moved out of From
// earlier (From holds the tool's own "moved" tombstone, see move.log) - they came from From. Live To
// sessions are never touched. Nothing is cleared when From has nothing to move or any copy failed or was
// refused. Sessions the user deleted in From (a deleted_<id> tombstone in a From org, not written by this
// tool, at least as new as the session) are neither copied nor removed, in every mode.
//
//	ClaudeSessionMove.exe --cli names [--root <...\claude-code-sessions>] [--config <dir>] --out <names.json>
//
// Returns the uuid -> email map that DetectNames finds (~/.claude.json oauthAccount + the app's IndexedDB
// cache next to the root; without --root every discovered root). Read-only: accounts.json is not written.
// Exit codes: 0 = ran (see errors/notes in the result), 1 = fatal, 2 = bad arguments.

const (
	cliOK    = 0
	cliFatal = 1
	cliUsage = 2
)

type cliOpts struct {
	Cmd        string
	From       string
	To         string
	Root       string
	Config     string
	Out        string
	RemoveFrom bool
	OnConflict string // skip | newer
	ToOrg      string
	ClearTo    bool // move house
}

// cliPlanItem is one From session and what copy does with it.
type cliPlanItem struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Action     string `json:"action"` // copy | untombstone | same | overwrite | stale | skip | imported | tombstoned | fromDeleted
	Reason     string `json:"reason,omitempty"`
	FromLast   int64  `json:"fromLast"`
	ToLast     int64  `json:"toLast,omitempty"`
	ToCopies   int    `json:"toCopies"`
	SameCli    bool   `json:"sameCli"`
	RemoveFrom bool   `json:"removeFrom"` // with --remove-from: the From copy would be removed (backup + tombstone)
}

// cliClearItem is one To session that --clear-to would remove (remove) or must leave (live).
type cliClearItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Last   int64  `json:"last"`
	Recent bool   `json:"recent"` // active in the last 24 h
	Action string `json:"action"` // remove | live
}

type cliResult struct {
	OK           bool              `json:"ok"`
	Error        string            `json:"error,omitempty"`
	Cmd          string            `json:"cmd"`
	Root         string            `json:"root"`
	From         string            `json:"from"`
	To           string            `json:"to"`
	OnConflict   string            `json:"onConflict,omitempty"`
	Total        int               `json:"total"`                  // From sessions considered
	ToOrgCreated string            `json:"toOrgCreated,omitempty"` // --to-org folder created by this run
	Names        map[string]string `json:"names,omitempty"`        // names command: uuid -> email
	Plan         []cliPlanItem     `json:"plan,omitempty"`         // plan command
	Counts       map[string]int    `json:"counts,omitempty"`       // plan command: action -> sessions
	Clear        []cliClearItem    `json:"clear,omitempty"`        // plan command with --clear-to
	KeptInTo     int               `json:"keptInTo,omitempty"`     // --clear-to: To sessions kept because they came from From earlier
	MoveResult
}

// scanOut finds --out anywhere in args so even a usage error can be reported to the caller.
func scanOut(args []string) string {
	for i, a := range args {
		for _, k := range []string{"--out", "-out"} {
			if a == k && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, k+"="); ok {
				return v
			}
		}
	}
	return ""
}

func parseCLI(args []string) (cliOpts, error) {
	o := cliOpts{Out: scanOut(args)}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return o, errors.New("usage: --cli copy|plan --from <uuid> --to <uuid> [--remove-from [--clear-to]] [--on-conflict skip|newer] [--to-org <uuid>] [--root <dir>] [--config <dir>] --out <file> | --cli names [--root <dir>] [--config <dir>] --out <file>")
	}
	o.Cmd = args[0]
	fs := flag.NewFlagSet("cli", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.From, "from", "", "")
	fs.StringVar(&o.To, "to", "", "")
	fs.StringVar(&o.Root, "root", "", "")
	fs.StringVar(&o.Config, "config", "", "")
	fs.StringVar(&o.Out, "out", "", "")
	fs.BoolVar(&o.RemoveFrom, "remove-from", false, "")
	fs.StringVar(&o.OnConflict, "on-conflict", "skip", "")
	fs.StringVar(&o.ToOrg, "to-org", "", "")
	fs.BoolVar(&o.ClearTo, "clear-to", false, "")
	err := fs.Parse(args[1:])
	if o.Out == "" {
		o.Out = scanOut(args) // StringVar reset it; parsing may also stop early
	}
	if err != nil {
		return o, err
	}
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case o.Cmd != "copy" && o.Cmd != "names" && o.Cmd != "plan":
		return o, fmt.Errorf("unknown command %q (copy | plan | names)", o.Cmd)
	case o.Out == "":
		return o, errors.New("--out is required")
	case o.Cmd == "names":
		if o.From != "" || o.To != "" || o.RemoveFrom || o.ToOrg != "" || o.ClearTo {
			return o, errors.New("names takes no --from/--to/--remove-from/--to-org/--clear-to")
		}
		return o, nil
	case !guidRx.MatchString(o.From) || !guidRx.MatchString(o.To):
		return o, errors.New("--from/--to must be account uuids")
	case o.From == o.To:
		return o, errors.New("From and To are the same")
	case o.OnConflict != "skip" && o.OnConflict != "newer":
		return o, fmt.Errorf("--on-conflict must be skip or newer, not %q", o.OnConflict)
	case o.ToOrg != "" && !guidRx.MatchString(o.ToOrg):
		return o, errors.New("--to-org must be an organization uuid")
	case o.ClearTo && !o.RemoveFrom:
		return o, errors.New("--clear-to needs --remove-from (move house moves the sessions)")
	}
	return o, nil
}

// cliRoot picks the sessions root. An explicit --root is trusted (local command line) but must be a
// claude-code-sessions folder; otherwise the GUI discovery is used, restricted to roots holding From.
// found=false means From has no session folder in any discovered root.
func (a *App) cliRoot(explicit, from string) (root string, found bool, err error) {
	if explicit != "" {
		r, err := filepath.Abs(explicit)
		if err != nil {
			return "", false, err
		}
		if !strings.EqualFold(filepath.Base(r), "claude-code-sessions") {
			return "", false, errors.New("--root must be a claude-code-sessions folder")
		}
		if st, err := os.Stat(r); err != nil || !st.IsDir() {
			return "", false, errors.New("--root folder not found")
		}
		roots := a.Roots()
		known := false
		for _, x := range roots {
			if x == r {
				known = true
			}
		}
		if !known {
			extra := append(append([]string{}, roots...), r)
			a.RootsFn = func() []string { return extra }
		}
		return r, true, nil
	}
	var cands []string
	for _, r := range a.Roots() {
		if st, err := os.Stat(filepath.Join(r, from)); err == nil && st.IsDir() {
			cands = append(cands, r)
		}
	}
	if len(cands) == 0 {
		return "", false, nil
	}
	return DefaultRoot(cands), true, nil
}

// CLINames collects uuid -> email without writing accounts.json. An explicit --root must be named
// claude-code-sessions and its data folder must exist (the root itself may not exist yet on a fresh login).
func (a *App) CLINames(o cliOpts, res *cliResult) error {
	var roots []string
	if o.Root != "" {
		r, err := filepath.Abs(o.Root)
		if err != nil {
			return err
		}
		if !strings.EqualFold(filepath.Base(r), "claude-code-sessions") {
			return errors.New("--root must be a claude-code-sessions folder")
		}
		if st, err := os.Stat(filepath.Dir(r)); err != nil || !st.IsDir() {
			return errors.New("--root data folder not found")
		}
		roots = []string{r}
	} else {
		roots = a.Roots()
	}
	names := map[string]string{}
	a.detectHomeName(names)
	for _, r := range roots {
		a.detectIDBNames(r, names)
	}
	if len(roots) > 0 {
		res.Root = roots[0]
	}
	res.Names = names
	return nil
}

// ---------- tombstones this tool wrote when moving a session out ----------

var (
	logStartRx  = regexp.MustCompile(`\[(move-\d{6})\] start root=.* from=([0-9a-f-]{36}) to=([0-9a-f-]{36}) `)
	logRemoveRx = regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)  \[(move-\d{6})\] remove .*[\\/]local_[0-9a-f-]{36}\.json cli=.* tombstone=(.+)$`)
	logWhyRx    = regexp.MustCompile(` why=(moved|cleared) ts=(\d+) tombstone=`)
)

// movedOutMark is what move.log says about one tombstone this tool wrote.
type movedOutMark struct {
	ts    int64     // exact tombstone content (new log lines)
	at    time.Time // log line time (older lines without ts)
	moved bool      // RemoveFrom (the session lives on elsewhere), not move-house clearing
}

// movedOutTombstones reads move.log (read-only) and returns tombstone path (cleaned, lower-case) -> mark.
// Later lines win, so a tombstone that was removed and written again is judged by its latest write.
func (a *App) movedOutTombstones() map[string]movedOutMark {
	out := map[string]movedOutMark{}
	f, err := os.Open(filepath.Join(a.ConfigDir, "move.log"))
	if err != nil {
		return out
	}
	defer f.Close()
	runFrom := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if m := logStartRx.FindStringSubmatch(line); m != nil {
			runFrom[m[1]] = m[2]
			continue
		}
		m := logRemoveRx.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		tomb := filepath.Clean(strings.TrimSpace(m[3]))
		mk := movedOutMark{}
		if w := logWhyRx.FindStringSubmatch(line); w != nil {
			mk.moved = w[1] == "moved"
			mk.ts, _ = strconv.ParseInt(w[2], 10, 64)
		} else {
			// older line: RemoveFrom removals are the ones in the run's From account
			acct := filepath.Base(filepath.Dir(filepath.Dir(tomb)))
			mk.moved = acct == runFrom[m[2]]
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], time.Local); err == nil {
				mk.at = t
			}
		}
		out[strings.ToLower(tomb)] = mk
	}
	return out
}

// toolMovedTombstone: the tombstone at path is one this tool wrote when it moved the session out (and it
// has not been rewritten since, e.g. by the app when the user deleted the session again).
func toolMovedTombstone(path string, marks map[string]movedOutMark) bool {
	mk, ok := marks[strings.ToLower(filepath.Clean(path))]
	if !ok || !mk.moved {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return false
	}
	if mk.ts != 0 {
		return v == mk.ts
	}
	if mk.at.IsZero() {
		return false
	}
	d := time.UnixMilli(v).Sub(mk.at)
	return d > -10*time.Second && d < 10*time.Second
}

// userDeletedInFrom: a From org holds a deleted_<id> tombstone that this tool did not write when moving the
// session out, and it is at least as new as the session's newest copy (activity after a deletion means
// the session lives on).
func userDeletedInFrom(root, from, id string, src *Copy, marks map[string]movedOutMark) bool {
	var newest int64
	if src != nil {
		newest = max(src.Last, src.Mtime)
	}
	for _, org := range orgsOf(root, from) {
		tomb := filepath.Join(root, from, org, "deleted_"+id)
		if !exists(tomb) || toolMovedTombstone(tomb, marks) {
			continue
		}
		b, err := os.ReadFile(tomb)
		if err != nil {
			return true
		}
		ts, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || ts >= newest {
			return true
		}
	}
	return false
}

// ---------- decisions (shared by copy and plan) ----------

func (a *App) cliDecide(root string, o cliOpts) []cliPlanItem {
	files := newestFiles(root, o.From)
	tOrgs := orgsOf(root, o.To)
	if len(tOrgs) == 0 && o.ToOrg != "" {
		tOrgs = []string{o.ToOrg}
	}
	marks := a.movedOutTombstones()
	ids := make([]string, 0, len(files))
	for id := range files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]cliPlanItem, 0, len(ids))
	for _, id := range ids {
		it := cliPlanItem{ID: id, Title: id[:8]}
		userDead, toolDead := false, false
		for _, org := range tOrgs {
			tomb := filepath.Join(root, o.To, org, "deleted_"+id)
			if !exists(tomb) {
				continue
			}
			if toolMovedTombstone(tomb, marks) {
				toolDead = true
			} else {
				userDead = true
			}
		}
		pi := a.classify(root, o.From, o.To, id)
		if pi.From != nil {
			it.Title, it.FromLast = pi.From.Title, pi.From.Last
		}
		it.ToCopies = len(pi.To)
		if len(pi.To) > 0 && pi.From != nil {
			it.ToLast = maxLast(pi.To)
			it.SameCli = pi.From.Cli != ""
			for _, c := range pi.To {
				if c.Cli != pi.From.Cli {
					it.SameCli = false
				}
			}
		}
		switch {
		case userDeletedInFrom(root, o.From, id, pi.From, marks):
			it.Action, it.Reason = "fromDeleted", "session deleted in From"
		case userDead:
			it.Action, it.Reason = "tombstoned", "session deleted in To"
		case pi.Status == "missing":
			it.Action, it.Reason = "skip", "the From copy cannot be read"
		case pi.Status == "new" && toolDead:
			it.Action, it.Reason = "untombstone", "deletion mark left by this tool when moving: copied back"
		case pi.Status == "new":
			it.Action = "copy"
		case pi.Status == "same":
			it.Action = "same"
		case pi.Status == "imported":
			it.Action, it.Reason = "imported", "already there as an imported copy"
		case o.OnConflict != "newer":
			it.Action, it.Reason = "skip", "conflict"
		case pi.FromNewer && pi.ToLive:
			it.Action, it.Reason = "skip", "in use in To"
		case pi.FromNewer:
			it.Action, it.Reason = "overwrite", "From is newer"
		case coversSrc(pi.To, tOrgs, *pi.From):
			it.Action, it.Reason = "stale", "To has the same conversation, as new or newer"
		default:
			it.Action, it.Reason = "skip", "conflict: a different conversation, or missing in some organizations"
		}
		if o.RemoveFrom {
			switch it.Action {
			case "copy", "untombstone", "same", "overwrite", "stale", "imported":
				it.RemoveFrom = !a.isLive(root, o.From, id)
			}
		}
		out = append(out, it)
	}
	return out
}

// cliClearSet: for --clear-to, the To sessions to keep besides ids (this tool moved them out of From
// earlier: From holds its own "moved" tombstone) and what the clear would do with the rest. Every clear
// candidate is forced (24 h rule waived: the user chose move house); live ones stay protected.
func (a *App) cliClearSet(root string, o cliOpts, ids []string) (keep []string, list []ClearItem, force []string) {
	marks := a.movedOutTombstones()
	picked := setOf(ids)
	fOrgs := orgsOf(root, o.From)
	for id := range newestFiles(root, o.To) {
		if picked[id] {
			continue
		}
		for _, org := range fOrgs {
			if tomb := filepath.Join(root, o.From, org, "deleted_"+id); exists(tomb) && toolMovedTombstone(tomb, marks) {
				keep = append(keep, id)
				break
			}
		}
	}
	sort.Strings(keep)
	k := setOf(ids)
	for _, id := range keep {
		k[id] = true
	}
	all := map[string]bool{}
	for _, c := range a.clearPlan(root, o.To, k, nil) {
		all[c.ID] = true
		force = append(force, c.ID)
	}
	return keep, a.clearPlan(root, o.To, k, all), force
}

func toCLIClear(list []ClearItem) []cliClearItem {
	out := []cliClearItem{}
	for _, c := range list {
		act := "remove"
		if c.Action == "live" {
			act = "live"
		}
		out = append(out, cliClearItem{ID: c.ID, Title: c.Title, Last: c.Last, Recent: c.Active24, Action: act})
	}
	return out
}

// CLICopy runs Move for every From session according to cliDecide.
func (a *App) CLICopy(o cliOpts, res *cliResult) error {
	root, found, err := a.cliRoot(o.Root, o.From)
	if err != nil {
		return err
	}
	res.OnConflict = o.OnConflict
	if !found || len(orgsOf(root, o.From)) == 0 {
		res.Root = root
		res.Notes = append(res.Notes, "the From account has no sessions")
		a.Logf("[cli] nothing to do: no session folder for from=%s root=%q", o.From, root)
		return nil
	}
	res.Root = root
	if len(orgsOf(root, o.To)) == 0 {
		if o.ToOrg == "" {
			return fmt.Errorf("the To account (%s) has no organization folder: sign in to it once in the app so the session folder is created, then run again (organization ids are never guessed)", o.To[:8])
		}
		d := filepath.Join(root, o.To, o.ToOrg)
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
		res.ToOrgCreated = o.ToOrg
		a.Logf("[cli] mkdir %s (--to-org)", d)
	}
	items := a.cliDecide(root, o)
	ids := make([]string, 0, len(items))
	resolve := map[string]string{}
	for _, it := range items {
		switch it.Action {
		case "tombstoned":
			res.Notes = append(res.Notes, fmt.Sprintf("Skipped: %s - session deleted in To", it.ID[:8]))
			a.Logf("[cli] skip id=%s: tombstoned in to=%s", it.ID, o.To)
			continue
		case "fromDeleted":
			res.Notes = append(res.Notes, fmt.Sprintf("Skipped: %s - session deleted in From", it.ID[:8]))
			a.Logf("[cli] skip id=%s: deleted by the user in from=%s", it.ID, o.From)
			continue
		case "overwrite":
			resolve[it.ID] = "overwrite"
		case "stale":
			resolve[it.ID] = "stale"
		default:
			resolve[it.ID] = "skip"
		}
		if it.Action == "untombstone" {
			a.Logf("[cli] id=%s: To tombstone was written by this tool when moving it out, copying back", it.ID)
		}
		ids = append(ids, it.ID)
	}
	res.Total = len(items)
	req := MoveReq{Root: root, From: o.From, To: o.To, IDs: ids, RemoveFrom: o.RemoveFrom, Resolve: resolve}
	if o.ClearTo {
		keep, list, force := a.cliClearSet(root, o, ids)
		removable := 0
		for _, c := range list {
			if c.Action == "remove" {
				removable++
			}
		}
		res.KeptInTo = len(keep)
		switch {
		case len(ids) == 0:
			res.Notes = append(res.Notes, "move house: nothing to move from From, so To was not emptied")
			a.Logf("[cli] clear-to skipped: nothing to move from=%s", o.From)
		case removable == 0:
			a.Logf("[cli] clear-to: nothing to clear in to=%s (kept from earlier moves=%d)", o.To, len(keep))
		default:
			req.ClearTo, req.KeepTo, req.Force24h, req.Confirm = true, keep, force, &removable
			a.Logf("[cli] clear-to: confirm=%d forced=%d keptFromEarlierMoves=%d", removable, len(force), len(keep))
		}
	}
	mr, err := a.Move(req)
	notes := res.Notes
	res.MoveResult = mr
	res.Notes = append(notes, mr.Notes...)
	return err
}

// CLIPlan reports cliDecide without changing anything (only the --out file is written by runCLI).
func (a *App) CLIPlan(o cliOpts, res *cliResult) error {
	root, found, err := a.cliRoot(o.Root, o.From)
	if err != nil {
		return err
	}
	res.Root, res.OnConflict = root, o.OnConflict
	res.Counts = map[string]int{}
	if !found || len(orgsOf(root, o.From)) == 0 {
		res.Notes = append(res.Notes, "the From account has no sessions")
		return nil
	}
	if len(orgsOf(root, o.To)) == 0 && o.ToOrg == "" {
		res.Notes = append(res.Notes, "the To account has no organization folder: copy fails without --to-org")
	}
	res.Plan = a.cliDecide(root, o)
	res.Total = len(res.Plan)
	ids := []string{}
	for _, it := range res.Plan {
		res.Counts[it.Action]++
		if it.RemoveFrom {
			res.Counts["removeFrom"]++
		}
		if it.Action != "tombstoned" && it.Action != "fromDeleted" {
			ids = append(ids, it.ID)
		}
	}
	if o.ClearTo {
		keep, list, _ := a.cliClearSet(root, o, ids)
		res.KeptInTo = len(keep)
		res.Clear = toCLIClear(list)
		if len(ids) == 0 {
			res.Notes = append(res.Notes, "move house: nothing to move from From, so To was not emptied")
			res.Clear = []cliClearItem{}
		}
		for _, c := range res.Clear {
			if c.Action == "remove" {
				res.Counts["clear"]++
				if c.Recent {
					res.Counts["clearRecent"]++
				}
			} else {
				res.Counts["clearLive"]++
			}
		}
	}
	return nil
}

func writeCLIResult(path string, r cliResult) error {
	if r.Errors == nil {
		r.Errors = []string{}
	}
	if r.Notes == nil {
		r.Notes = []string{}
	}
	if r.Imported == nil {
		r.Imported = []Imported{}
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// runCLI is the --cli entry point. mk builds the App for a tool data folder ("" = default); tests inject it.
func runCLI(args []string, mk func(configDir string) (*App, error)) int {
	if mk == nil {
		mk = func(cfg string) (*App, error) {
			if cfg == "" {
				return NewApp()
			}
			return newAppAt(cfg)
		}
	}
	o, perr := parseCLI(args)
	res := cliResult{Cmd: o.Cmd, From: o.From, To: o.To}
	res.Errors, res.Notes, res.Imported = []string{}, []string{}, []Imported{}
	if perr != nil {
		res.Error = perr.Error()
		if o.Out != "" {
			_ = writeCLIResult(o.Out, res)
		}
		return cliUsage
	}
	cfg := o.Config
	if cfg != "" {
		if abs, err := filepath.Abs(cfg); err == nil {
			cfg = abs
		}
	}
	app, err := mk(cfg)
	if err != nil {
		res.Error = err.Error()
		_ = writeCLIResult(o.Out, res)
		return cliFatal
	}
	quiet := o.Cmd == "plan" // read-only: not even move.log
	logf := func(format string, args ...any) {
		if !quiet {
			app.Logf(format, args...)
		}
	}
	logf("[cli] start cmd=%s from=%s to=%s removeFrom=%t clearTo=%t onConflict=%s toOrg=%s root=%q", o.Cmd, o.From, o.To, o.RemoveFrom, o.ClearTo, o.OnConflict, o.ToOrg, o.Root)
	code := cliOK
	run := app.CLICopy
	switch o.Cmd {
	case "names":
		run = app.CLINames
	case "plan":
		run = app.CLIPlan
	}
	if err := run(o, &res); err != nil {
		res.Error = err.Error()
		code = cliFatal
		logf("[cli] fatal: %v", err)
	} else {
		res.OK = true
	}
	switch o.Cmd {
	case "names":
		logf("[cli] done ok=%t names=%d", res.OK, len(res.Names))
	case "copy":
		logf("[cli] done ok=%t moved=%d skipped=%d removed=%d cleared=%d clearedRecent=%d errors=%d notes=%d", res.OK, res.Moved, res.Skipped, res.Removed, res.Cleared, res.ClearedRecent, len(res.Errors), len(res.Notes))
	}
	if err := writeCLIResult(o.Out, res); err != nil {
		logf("[cli] cannot write result %s: %v", o.Out, err)
		return cliFatal
	}
	return code
}
