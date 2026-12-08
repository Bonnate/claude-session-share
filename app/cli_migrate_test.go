package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// --clear-to (move house): To ends with exactly From's sessions, From is emptied, nothing is lost (backups + tombstones).

const (
	sidB1 = "b1b1b1b1-5555-4555-8555-555555555551"
	sidB2 = "b2b2b2b2-5555-4555-8555-555555555552"
	sidM3 = "eeeeeeee-6666-4666-8666-666666666666"
)

func migrate(e *env, from, to string, extra ...string) (int, cliResult) {
	return e.cli(append([]string{"copy", "--from", from, "--to", to, "--root", e.root, "--on-conflict", "newer", "--remove-from", "--clear-to"}, extra...)...)
}

// liveIDs lists the session ids with a local_<id>.json in any org of acct.
func liveIDs(e *env, acct string) map[string]bool {
	m := map[string]bool{}
	for id := range newestFiles(e.root, acct) {
		m[id] = true
	}
	return m
}

func tombstone(t *testing.T, e *env, acct, org, id string, ts int64) string {
	t.Helper()
	dir := filepath.Join(e.root, acct, org)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "deleted_"+id)
	if err := os.WriteFile(p, []byte(strconv.FormatInt(ts, 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func backups(t *testing.T, e *env, suffix string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(filepath.Join(e.app.ConfigDir, "backup"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, suffix) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestCLIClearToKeepsOnlyFromSessions(t *testing.T) {
	e := newEnv(t)
	a1 := e.sess(acctA, org1, sid1, "one-new", "cli-one", ms(day5)+500, day5)
	a2 := e.sess(acctA, org1, sid2, "two", "cli-two", ms(day5)+100, day5)
	b1 := e.sess(acctB, org1, sid1, "one-old", "cli-one", ms(day5), day5)
	e.sess(acctB, org1, sidB1, "b-only-1", "cli-b1", ms(day5)-100, day5)
	e.sess(acctB, org1, sidB2, "b-only-2", "cli-b2", ms(day5)-200, day5)
	want1, want2 := readFile(t, a1), readFile(t, a2)

	code, r := migrate(e, acctA, acctB)
	if code != cliOK || !r.OK || len(r.Errors) != 0 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if r.Moved != 2 || r.Removed != 2 || r.Cleared != 2 || r.ClearedRecent != 0 {
		t.Fatalf("counts: %+v", r.MoveResult)
	}
	if got := liveIDs(e, acctB); len(got) != 2 || !got[sid1] || !got[sid2] {
		t.Fatalf("To must hold exactly From's sessions: %v", got)
	}
	if readFile(t, b1) != want1 || readFile(t, filepath.Join(e.root, acctB, org1, "local_"+sid2+".json")) != want2 {
		t.Fatal("To does not hold From's (newest) versions")
	}
	if got := liveIDs(e, acctA); len(got) != 0 {
		t.Fatalf("From must be emptied: %v", got)
	}
	for _, id := range []string{sidB1, sidB2} {
		if !exists(filepath.Join(e.root, acctB, org1, "deleted_"+id)) {
			t.Fatalf("cleared To session %s has no tombstone", id[:8])
		}
	}
	if n := len(backups(t, e, ".removed")); n != 4 {
		t.Fatalf("2 From + 2 cleared To sessions must be backed up, got %d", n)
	}
	if n := len(backups(t, e, ".replaced")); n != 1 {
		t.Fatalf("overwritten To copy must be backed up, got %d", n)
	}
	if !strings.Contains(logText(e), "why=cleared") {
		t.Fatal("clear not recorded in move.log")
	}

	// idempotent: second run changes nothing and reports 0 everywhere
	before := snapshot(t, e.root)
	code, r = migrate(e, acctA, acctB)
	if code != cliOK || !r.OK || r.Moved != 0 || r.Skipped != 0 || r.Removed != 0 || r.Cleared != 0 || r.ClearedRecent != 0 || len(r.Errors) != 0 {
		t.Fatalf("rerun: code=%d res=%+v", code, r)
	}
	if !sameSnap(before, snapshot(t, e.root)) {
		t.Fatal("rerun changed files")
	}
}

func TestCLIClearToRecentAndLive(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctB) // right after a switch the destination is the logged-in account
	e.sess(acctA, org1, sid1, "one", "cli-one", ms(day5), day5)
	recent := e.sess(acctB, org1, sidB1, "b-recent", "cli-b1", ms(hour2), hour2)
	live := e.sess(acctB, org1, sidB2, "b-live", "cli-b2", ms(min5), min5)
	code, r := migrate(e, acctA, acctB)
	if code != cliOK || r.Moved != 1 || r.Cleared != 1 || r.ClearedRecent != 1 || len(r.Errors) != 0 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if exists(recent) || !exists(live) {
		t.Fatal("24h-active To session must be cleared (user chose move house); live one must stay")
	}
	if !hasNote(r, "Kept in To") {
		t.Fatalf("live To session not reported: %+v", r.Notes)
	}
	code, r = migrate(e, acctA, acctB)
	if code != cliOK || r.Moved != 0 || r.Removed != 0 || r.Cleared != 0 || len(r.Errors) != 0 {
		t.Fatalf("rerun: %+v", r)
	}
}

func TestCLIClearToBlockedByFailure(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one", ms(day5), day5)
	bad := filepath.Join(e.root, acctA, org1, "local_"+sid2+".json")
	if err := os.WriteFile(bad, []byte(`{"title":"broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	bOnly := e.sess(acctB, org1, sidB1, "b-only", "cli-b1", ms(day5), day5)
	code, r := migrate(e, acctA, acctB)
	if code != cliOK || r.Cleared != 0 || !exists(bOnly) {
		t.Fatalf("a failed copy must block the clear: code=%d res=%+v", code, r)
	}
	found := false
	for _, er := range r.Errors {
		found = found || strings.Contains(er, "skipped emptying To")
	}
	if !found || !exists(bad) {
		t.Fatalf("clear skip not reported or broken From removed: %+v", r.Errors)
	}
}

func TestCLIClearToNothingFromNoClear(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(filepath.Join(e.root, acctA, org1), 0o755); err != nil {
		t.Fatal(err)
	}
	e.sess(acctB, org1, sidB1, "b-only", "cli-b1", ms(day5), day5)
	before := snapshot(t, e.root)
	code, r := migrate(e, acctA, acctB)
	if code != cliOK || r.Cleared != 0 || len(r.Errors) != 0 || !hasNote(r, "was not emptied") || !sameSnap(before, snapshot(t, e.root)) {
		t.Fatalf("empty From must never empty To: code=%d res=%+v", code, r)
	}
}

// A session this tool moved out of From earlier (move.log "moved" tombstone in From) came from From:
// a later move house must not clear it from To.
func TestCLIClearToKeepsSessionsMovedOutEarlier(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one", ms(day5), day5)
	if err := os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, r := copyNewer(e, acctA, acctB, "--remove-from"); code != cliOK || r.Removed != 1 {
		t.Fatalf("setup move: %+v", r)
	}
	e.sess(acctA, org1, sid2, "two", "cli-two", ms(day5)+10, day5)
	e.sess(acctB, org1, sidB1, "b-only", "cli-b1", ms(day5), day5)
	code, r := migrate(e, acctA, acctB)
	if code != cliOK || r.Moved != 1 || r.Cleared != 1 || r.KeptInTo != 1 || len(r.Errors) != 0 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if got := liveIDs(e, acctB); len(got) != 2 || !got[sid1] || !got[sid2] {
		t.Fatalf("To must keep the earlier-moved session and the new one: %v", got)
	}
}

func TestCLIFromDeletedStaysDeleted(t *testing.T) {
	e := newEnv(t)
	dead := e.sess(acctA, org1, sid1, "deleted-in-from", "cli-one", ms(day5), day5)
	tombstone(t, e, acctA, org2, sid1, ms(day5)+1000) // the app hid it in the other org after its last activity
	e.sess(acctA, org1, sid2, "alive", "cli-two", ms(hour2), day5)
	tombstone(t, e, acctA, org2, sid2, ms(day5)) // older than the activity: the session lives on
	e.sess(acctB, org1, sidB1, "b-only", "cli-b1", ms(day5), day5)
	deadBody := readFile(t, dead)

	code, r := migrate(e, acctA, acctB)
	if code != cliOK || r.Moved != 1 || len(r.Errors) != 0 || !hasNote(r, "deleted in From") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if got := liveIDs(e, acctB); len(got) != 1 || !got[sid2] {
		t.Fatalf("To must hold only the live From session: %v", got)
	}
	if !exists(dead) || readFile(t, dead) != deadBody {
		t.Fatal("deleted From session must be left as it is")
	}
	// the plain copy mode does not resurrect it either
	e2 := newEnv(t)
	e2.sess(acctA, org1, sid1, "deleted-in-from", "cli-one", ms(day5), day5)
	tombstone(t, e2, acctA, org2, sid1, ms(day5)+1000)
	if err := os.MkdirAll(filepath.Join(e2.root, acctB, org1), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, r := e2.cli("copy", "--from", acctA, "--to", acctB, "--root", e2.root); code != cliOK || r.Moved != 0 {
		t.Fatalf("copy mode: %+v", r)
	}
}

func TestCLIPlanShowsClears(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctB)
	e.sess(acctA, org1, sid1, "one", "cli-one", ms(day5)+500, day5)
	e.sess(acctB, org1, sid1, "one-old", "cli-one", ms(day5), day5)
	e.sess(acctB, org1, sidB1, "b-old", "cli-b1", ms(day5), day5)
	e.sess(acctB, org1, sidB2, "b-recent", "cli-b2", ms(hour2), hour2)
	e.sess(acctB, org1, sidM3, "b-live", "cli-b3", ms(min5), min5)
	before := snapshot(t, filepath.Dir(e.root))
	code, r := e.cli("plan", "--from", acctA, "--to", acctB, "--root", e.root, "--on-conflict", "newer", "--remove-from", "--clear-to")
	if code != cliOK || !r.OK {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if r.Counts["overwrite"] != 1 || r.Counts["clear"] != 2 || r.Counts["clearRecent"] != 1 || r.Counts["clearLive"] != 1 || len(r.Clear) != 3 {
		t.Fatalf("counts=%v clear=%+v", r.Counts, r.Clear)
	}
	titles := map[string]string{}
	for _, c := range r.Clear {
		titles[c.Title] = c.Action
	}
	if titles["b-old"] != "remove" || titles["b-recent"] != "remove" || titles["b-live"] != "live" {
		t.Fatalf("clear list: %+v", r.Clear)
	}
	if !sameSnap(before, snapshot(t, filepath.Dir(e.root))) {
		t.Fatal("plan changed files")
	}
	if _, err := os.Stat(filepath.Join(e.app.ConfigDir, "move.log")); err == nil {
		t.Fatal("plan wrote move.log")
	}
}

func TestCLIClearToNeedsRemoveFrom(t *testing.T) {
	e := newEnv(t)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root, "--clear-to")
	if code != cliUsage || !strings.Contains(r.Error, "--remove-from") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
}
