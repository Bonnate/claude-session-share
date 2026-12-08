package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func timeParseLocal(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
}

// --on-conflict newer / stale duplicates / --to-org / plan / tombstones this tool wrote.

func copyNewer(e *env, from, to string, extra ...string) (int, cliResult) {
	return e.cli(append([]string{"copy", "--from", from, "--to", to, "--root", e.root, "--on-conflict", "newer"}, extra...)...)
}

func TestCLINewerOverwritesOlderTo(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0)+100, t0)
	dst := e.sess(acctB, org1, sid1, "one-old", "cli-one-0001", ms(t0), t0)
	code, r := copyNewer(e, acctA, acctB)
	if code != cliOK || !r.OK || r.Moved != 1 || r.Removed != 0 || len(r.Errors) != 0 || r.OnConflict != "newer" {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if readFile(t, dst) != readFile(t, src) {
		t.Fatal("older To copy not overwritten with From's")
	}
	if bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_"+sid1+".json.*.replaced")); len(bk) != 1 {
		t.Fatalf("overwritten To copy not backed up: %v", bk)
	}
	if f := importedFiles(t, filepath.Join(e.root, acctB)); len(f) != 0 {
		t.Fatalf("newer must overwrite, not import: %v", f)
	}
	// idempotent: nothing moved or removed, nothing changes
	before := snapshot(t, e.root)
	code, r = copyNewer(e, acctA, acctB)
	if code != cliOK || r.Moved != 0 || r.Removed != 0 || r.Skipped != 1 || !sameSnap(before, snapshot(t, e.root)) {
		t.Fatalf("rerun: code=%d res=%+v", code, r)
	}
}

func TestCLINewerOverwritesEveryToOrg(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-new", ms(t0)+100, t0)
	d1 := e.sess(acctB, org1, sid1, "one-old", "cli-one-old", ms(t0), t0)
	d2 := e.sess(acctB, org2, sid1, "one-old", "cli-one-old", ms(t0)+50, t0)
	code, r := copyNewer(e, acctA, acctB)
	if code != cliOK || r.Moved != 1 || readFile(t, d1) != readFile(t, src) || readFile(t, d2) != readFile(t, src) {
		t.Fatalf("code=%d res=%+v", code, r)
	}
}

func TestCLINewerSkipsWhenFromOlder(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	dst := e.sess(acctB, org1, sid1, "one-b", "cli-other-002", ms(t0)+100, t0)
	before := snapshot(t, e.root)
	code, r := copyNewer(e, acctA, acctB, "--remove-from")
	if code != cliOK || r.Moved != 0 || r.Removed != 0 || !hasNote(r, "conflict") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if !sameSnap(before, snapshot(t, e.root)) || !exists(src) || !exists(dst) {
		t.Fatal("different conversation (cliSessionId) must never be removed or overwritten")
	}
}

func TestCLINewerDoesNotOverwriteLiveTo(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctB)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(nowT), t0)
	dst := e.sess(acctB, org1, sid1, "one-b", "cli-one-0001", ms(min5)-1, min5)
	before := snapshot(t, e.root)
	code, r := copyNewer(e, acctA, acctB, "--remove-from")
	if code != cliOK || r.Moved != 0 || r.Removed != 0 || !sameSnap(before, snapshot(t, e.root)) || !exists(src) || !exists(dst) {
		t.Fatalf("live To: code=%d res=%+v", code, r)
	}
}

// Today's case: From holds OLDER copies with the same cliSessionId (left by an earlier copy).
func TestCLIMoveRemovesStaleDuplicates(t *testing.T) {
	e := newEnv(t)
	old1 := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	old2 := e.sess(acctA, org2, sid1, "one", "cli-one-0001", ms(t0), t0)
	keep := e.sess(acctB, org1, sid1, "one-newer", "cli-one-0001", ms(t0)+500, t0)
	toBefore := snapshot(t, filepath.Join(e.root, acctB))
	code, r := copyNewer(e, acctA, acctB, "--remove-from")
	if code != cliOK || r.Moved != 0 || r.Skipped != 1 || r.Removed != 2 || len(r.Errors) != 0 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if exists(old1) || exists(old2) || !exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) || !exists(filepath.Join(e.root, acctA, org2, "deleted_"+sid1)) {
		t.Fatal("stale From copies must be removed with tombstones")
	}
	if bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_"+sid1+".json.*.removed")); len(bk) != 2 {
		t.Fatalf("removed copies not backed up: %v", bk)
	}
	if !sameSnap(toBefore, snapshot(t, filepath.Join(e.root, acctB))) || !exists(keep) {
		t.Fatal("To must be untouched")
	}
	code, r = copyNewer(e, acctA, acctB, "--remove-from")
	if code != cliOK || r.Moved != 0 || r.Skipped != 0 || r.Removed != 0 {
		t.Fatalf("rerun must be 0/0/0: code=%d res=%+v", code, r)
	}
	// copy mode (no --remove-from) never removes
	e2 := newEnv(t)
	o := e2.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	e2.sess(acctB, org1, sid1, "one-newer", "cli-one-0001", ms(t0)+500, t0)
	if code, r = copyNewer(e2, acctA, acctB); code != cliOK || r.Skipped != 1 || r.Removed != 0 || !exists(o) {
		t.Fatalf("copy mode: code=%d res=%+v", code, r)
	}
}

func TestCLIStaleNeedsEveryToOrg(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	e.sess(acctB, org1, sid1, "one-newer", "cli-one-0001", ms(t0)+500, t0)
	e.sess(acctB, org2, sid2, "other", "cli-two-0002", ms(t0), t0) // org2 exists but lacks sid1
	code, r := copyNewer(e, acctA, acctB, "--remove-from")
	if code != cliOK || r.Removed != 0 || !exists(src) {
		t.Fatalf("a To org without the copy: From must stay: code=%d res=%+v", code, r)
	}
}

func TestCLISkipPolicyUnchanged(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	e.sess(acctB, org1, sid1, "one-newer", "cli-one-0001", ms(t0)+500, t0)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root, "--remove-from")
	if code != cliOK || r.Removed != 0 || !exists(src) || r.OnConflict != "skip" {
		t.Fatalf("default skip policy changed: code=%d res=%+v", code, r)
	}
}

func TestCLIToOrgCreatesExactlyOneFolder(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	code, r := copyNewer(e, acctA, acctB, "--to-org", org2)
	if code != cliOK || r.Moved != 1 || r.ToOrgCreated != org2 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	ents, _ := os.ReadDir(filepath.Join(e.root, acctB))
	if len(ents) != 1 || ents[0].Name() != org2 || !exists(filepath.Join(e.root, acctB, org2, "local_"+sid1+".json")) {
		t.Fatalf("To folders: %v", ents)
	}
	// an existing org folder: --to-org creates nothing more
	code, r = copyNewer(e, acctA, acctB, "--to-org", org1)
	if ents, _ = os.ReadDir(filepath.Join(e.root, acctB)); code != cliOK || len(ents) != 1 || r.ToOrgCreated != "" || r.Moved != 0 {
		t.Fatalf("second run created folders: %v res=%+v", ents, r)
	}
	if code, _ = e.cli("copy", "--from", acctA, "--to", acctB, "--to-org", "not-a-guid"); code != cliUsage {
		t.Fatalf("bad --to-org accepted: %d", code)
	}
	if code, _ = e.cli("copy", "--from", acctA, "--to", acctB, "--on-conflict", "always"); code != cliUsage {
		t.Fatalf("bad --on-conflict accepted: %d", code)
	}
}

// Sessions moved A -> B (tombstone in A written by this tool) follow the user back B -> A.
func TestCLIMovedOutTombstoneFollowsBack(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	if code, r := copyNewer(e, acctA, acctB, "--remove-from"); code != cliOK || r.Moved != 1 || r.Removed != 1 {
		t.Fatalf("A->B: code=%d res=%+v", code, r)
	}
	tombA := filepath.Join(e.root, acctA, org1, "deleted_"+sid1)
	if !exists(tombA) {
		t.Fatal("no tombstone in A")
	}
	code, r := copyNewer(e, acctB, acctA, "--remove-from")
	if code != cliOK || r.Moved != 1 || r.Removed != 1 || exists(tombA) || !exists(filepath.Join(e.root, acctA, org1, "local_"+sid1+".json")) {
		t.Fatalf("B->A must bring it back: code=%d res=%+v", code, r)
	}
	if bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "deleted_"+sid1+".*.undeleted")); len(bk) != 1 {
		t.Fatalf("tombstone not backed up before removal: %v", bk)
	}
	// the user deletes it in A afterwards (the app rewrites the tombstone): stays deleted
	e.sess(acctB, org1, sid1, "one", "cli-one-0001", ms(t0)+10, t0)
	_ = os.Remove(filepath.Join(e.root, acctA, org1, "local_"+sid1+".json"))
	_ = os.WriteFile(tombA, []byte("1799999999999"), 0o644)
	code, r = copyNewer(e, acctB, acctA, "--remove-from")
	if code != cliOK || r.Moved != 0 || !hasNote(r, "deleted in") || exists(filepath.Join(e.root, acctA, org1, "local_"+sid1+".json")) {
		t.Fatalf("user deletion resurrected: code=%d res=%+v", code, r)
	}
}

// Older move.log lines (before why/ts) are recognized by the run's From account and the log time.
func TestCLIMovedOutTombstoneFromOldLog(t *testing.T) {
	e := newEnv(t)
	e.sess(acctB, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	dirA := filepath.Join(e.root, acctA, org1)
	_ = os.MkdirAll(dirA, 0o755)
	tomb := filepath.Join(dirA, "deleted_"+sid1)
	logAt, _ := timeParseLocal("2026-11-10 09:00:00")
	_ = os.WriteFile(tomb, []byte(strconv.FormatInt(logAt.UnixMilli()+300, 10)), 0o644)
	_ = os.MkdirAll(e.app.ConfigDir, 0o755)
	lines := "2026-11-10 09:00:00  [move-090000] start root=" + e.root + " from=" + acctA + " to=" + acctB + " current= ids=" + sid1 + " removeFrom=true clearTo=false confirm=false force24h=0 resolve=map[]\n" +
		"2026-11-10 09:00:00  [move-090000] remove " + filepath.Join(dirA, "local_"+sid1+".json") + " cli=cli-one-0001 title=\"one\" tombstone=" + tomb + "\n"
	_ = os.WriteFile(filepath.Join(e.app.ConfigDir, "move.log"), []byte(lines), 0o644)
	code, r := e.cli("plan", "--from", acctB, "--to", acctA, "--root", e.root, "--on-conflict", "newer", "--remove-from")
	if code != cliOK || len(r.Plan) != 1 || r.Plan[0].Action != "untombstone" || !r.Plan[0].RemoveFrom {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	// same line, but the tombstone was rewritten much later (by the app): user deletion
	_ = os.WriteFile(tomb, []byte(strconv.FormatInt(logAt.UnixMilli()+3600000, 10)), 0o644)
	if _, r = e.cli("plan", "--from", acctB, "--to", acctA, "--root", e.root, "--on-conflict", "newer"); r.Plan[0].Action != "tombstoned" {
		t.Fatalf("rewritten tombstone: %+v", r.Plan)
	}
}

func TestCLIPlanIsReadOnly(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0)+100, t0)
	e.sess(acctB, org1, sid1, "one-old", "cli-one-0001", ms(t0), t0)
	e.sess(acctA, org1, sid2, "two", "cli-two-0002", ms(t0), t0)
	e.sess(acctB, org1, sid2, "two-newer", "cli-two-0002", ms(t0)+100, t0)
	e.sess(acctA, org1, sidC, "three", "cli-three-03", ms(t0), t0)
	before := snapshot(t, filepath.Dir(e.root))
	code, r := e.cli("plan", "--from", acctA, "--to", acctB, "--root", e.root, "--on-conflict", "newer", "--remove-from")
	if code != cliOK || !r.OK || r.Total != 3 || r.Counts["overwrite"] != 1 || r.Counts["stale"] != 1 || r.Counts["copy"] != 1 || r.Counts["removeFrom"] != 3 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if !sameSnap(before, snapshot(t, filepath.Dir(e.root))) {
		t.Fatal("plan changed the sessions folder")
	}
	if exists(filepath.Join(e.app.ConfigDir, "move.log")) || exists(filepath.Join(e.app.ConfigDir, "backup")) {
		t.Fatal("plan wrote move.log or backups")
	}
	// To without org folder: plan notes it, creates nothing
	e2 := newEnv(t)
	e2.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	if code, r = e2.cli("plan", "--from", acctA, "--to", acctB, "--root", e2.root); code != cliOK || !hasNote(r, "organization folder") || exists(filepath.Join(e2.root, acctB)) {
		t.Fatalf("plan without To org: code=%d res=%+v", code, r)
	}
}
