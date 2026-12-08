package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sidC = "eeeeeeee-5555-4555-8555-555555555555"

// runs the --cli entry point against the env app and returns exit code + parsed result file.
func (e *env) cli(args ...string) (int, cliResult) {
	e.t.Helper()
	out := filepath.Join(e.t.TempDir(), "result.json")
	code := runCLI(append(args, "--out", out), func(string) (*App, error) { return e.app, nil })
	var r cliResult
	b, err := os.ReadFile(out)
	if err != nil {
		e.t.Fatalf("no result file (code %d): %v", code, err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		e.t.Fatalf("bad result json: %v", err)
	}
	return code, r
}

func hasNote(r cliResult, sub string) bool {
	for _, n := range r.Notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func importedFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), importSuffix) {
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

func TestCLICopyAllSkipsConflictsAndIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	e.sess(acctA, org1, sid2, "two", "cli-two-0002", ms(t0), t0)
	conflict := e.sess(acctB, org1, sid2, "two-in-b", "cli-two-other", ms(t0)+5, t0)
	before := readFile(t, conflict)

	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root)
	if code != cliOK || !r.OK || r.Moved != 1 || r.Total != 2 || len(r.Errors) != 0 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if !hasNote(r, "conflict") {
		t.Fatalf("conflict not reported as skipped: %v", r.Notes)
	}
	if !exists(filepath.Join(e.root, acctB, org1, "local_"+sid1+".json")) {
		t.Fatal("sid1 not copied")
	}
	if readFile(t, conflict) != before {
		t.Fatal("conflicting To copy was changed")
	}
	if f := importedFiles(t, filepath.Join(e.root, acctB)); len(f) != 0 {
		t.Fatalf("duplicate imported: %v", f)
	}
	if r.Root != e.root || r.From != acctA || r.To != acctB || r.Run == "" {
		t.Fatalf("result fields: %+v", r)
	}

	code, r = e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root)
	if code != cliOK || !r.OK || r.Moved != 0 || r.Skipped != 1 || r.Removed != 0 {
		t.Fatalf("second run must move nothing: code=%d res=%+v", code, r)
	}
	if f := importedFiles(t, filepath.Join(e.root, acctB)); len(f) != 0 {
		t.Fatalf("duplicate imported on rerun: %v", f)
	}
	for _, id := range []string{sid1, sid2} {
		if !exists(filepath.Join(e.root, acctA, org1, "local_"+id+".json")) {
			t.Fatal("copy mode must keep From")
		}
	}
	if lt := logText(e); !strings.Contains(lt, "[cli] start") || !strings.Contains(lt, "[cli] done ok=true") {
		t.Fatalf("cli not logged: %s", lt)
	}
}

func TestCLIRemoveFrom(t *testing.T) {
	e := newEnv(t)
	p1 := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	p2 := e.sess(acctA, org1, sid2, "two", "cli-two-0002", ms(t0), t0)
	e.sess(acctB, org1, sid2, "two-in-b", "cli-two-other", ms(t0)+5, t0)

	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root, "--remove-from")
	if code != cliOK || r.Moved != 1 || r.Removed != 1 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if exists(p1) || !exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) {
		t.Fatal("moved session must be removed from From with a tombstone")
	}
	if !exists(p2) {
		t.Fatal("conflict-skipped session must stay in From")
	}
	if bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_"+sid1+".json.*.removed")); len(bk) != 1 {
		t.Fatalf("removed session not backed up: %v", bk)
	}
	code, r = e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root, "--remove-from")
	if code != cliOK || r.Moved != 0 || r.Removed != 0 || !exists(p2) {
		t.Fatalf("rerun: code=%d res=%+v", code, r)
	}
}

func TestCLIToWithoutOrgFailsWithoutInventingOne(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	before := snapshot(t, e.root)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root)
	if code != cliFatal || r.OK || !strings.Contains(r.Error, "organization folder") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if exists(filepath.Join(e.root, acctB)) {
		t.Fatal("must not create a To folder")
	}
	if !sameSnap(before, snapshot(t, e.root)) || !exists(src) {
		t.Fatal("sessions changed on failure")
	}
	if !strings.Contains(logText(e), "[cli] fatal") {
		t.Fatal("fatal not logged")
	}
}

func TestCLIToDeletedSessionNotResurrected(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	e.sess(acctA, org1, sidC, "three", "cli-three-03", ms(t0), t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	tomb := filepath.Join(e.root, acctB, org1, "deleted_"+sid1)
	_ = os.WriteFile(tomb, []byte("1700000000000"), 0o644)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root, "--remove-from")
	if code != cliOK || r.Moved != 1 || r.Removed != 1 || !hasNote(r, "deleted in") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if !exists(tomb) || exists(filepath.Join(e.root, acctB, org1, "local_"+sid1+".json")) {
		t.Fatal("session deleted in To was resurrected")
	}
	if !exists(filepath.Join(e.root, acctA, org1, "local_"+sid1+".json")) {
		t.Fatal("skipped session must stay in From")
	}
}

func TestCLIFromWithoutSessionsIsNoop(t *testing.T) {
	e := newEnv(t)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root)
	if code != cliOK || !r.OK || r.Moved != 0 || !hasNote(r, "no sessions") {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	code, r = e.cli("copy", "--from", acctA, "--to", acctB)
	if code != cliOK || !r.OK || r.Moved != 0 {
		t.Fatalf("discovery without From folder: code=%d res=%+v", code, r)
	}
}

func TestCLIBadArguments(t *testing.T) {
	e := newEnv(t)
	cases := [][]string{
		{"copy", "--from", acctA, "--to", acctA},
		{"copy", "--from", "nope", "--to", acctB},
		{"sync", "--from", acctA, "--to", acctB},
		{"copy", "--from", acctA, "--to", acctB, "extra"},
		{"--from", acctA, "--to", acctB},
	}
	for _, c := range cases {
		code, r := e.cli(c...)
		if code != cliUsage || r.OK || r.Error == "" {
			t.Fatalf("%v: code=%d res=%+v", c, code, r)
		}
	}
	if code := runCLI([]string{"copy", "--from", acctA, "--to", acctB}, func(string) (*App, error) { return e.app, nil }); code != cliUsage {
		t.Fatalf("missing --out: code=%d", code)
	}
}

func TestCLIRootDiscoveryPicksRootWithFrom(t *testing.T) {
	e := newEnv(t)
	other := filepath.Join(t.TempDir(), "x", "claude-code-sessions")
	_ = os.MkdirAll(filepath.Join(other, acctB, org1), 0o755)
	e.app.RootsFn = func() []string { return []string{other, e.root} }
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB)
	if code != cliOK || r.Root != e.root || r.Moved != 1 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
}

func TestCLIExplicitRoot(t *testing.T) {
	e := newEnv(t)
	code, r := e.cli("copy", "--from", acctA, "--to", acctB, "--root", t.TempDir())
	if code != cliFatal || !strings.Contains(r.Error, "claude-code-sessions") {
		t.Fatalf("non-sessions root accepted: code=%d res=%+v", code, r)
	}
	// an explicit root outside discovery is accepted (local command line), and Move's validRoot passes.
	e.app.RootsFn = func() []string { return nil }
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	code, r = e.cli("copy", "--from", acctA, "--to", acctB, "--root", e.root)
	if code != cliOK || r.Moved != 1 {
		t.Fatalf("explicit root: code=%d res=%+v", code, r)
	}
}

func TestCLIConfigDirOverride(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "one", "cli-one-0001", ms(t0), t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	cfg := filepath.Join(t.TempDir(), "toolcfg")
	out := filepath.Join(t.TempDir(), "r.json")
	code := runCLI([]string{"copy", "--from", acctA, "--to", acctB, "--root", e.root, "--config", cfg, "--out", out}, nil)
	if code != cliOK {
		t.Fatalf("code=%d result=%s", code, readFile(t, out))
	}
	if !strings.Contains(readFile(t, filepath.Join(cfg, "move.log")), "[cli] done ok=true") {
		t.Fatal("--config did not redirect move.log")
	}
}

func writeIDB(t *testing.T, base, acct, email string) {
	t.Helper()
	idb := filepath.Join(base, "IndexedDB", "x.leveldb")
	if err := os.MkdirAll(idb, 0o755); err != nil {
		t.Fatal(err)
	}
	blob := []byte(`uuid"$` + acct + `"` + "\x22" + `email_address"` + string([]byte{byte(len(email))}) + email)
	if err := os.WriteFile(filepath.Join(idb, "000003.log"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLINamesFromIndexedDBAndHome(t *testing.T) {
	e := newEnv(t)
	writeIDB(t, e.base, acctA, "a@example.org")
	_ = os.MkdirAll(e.app.Home, 0o755)
	_ = os.WriteFile(filepath.Join(e.app.Home, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"`+acctB+`","emailAddress":"b@example.org"}}`), 0o644)
	code, r := e.cli("names", "--root", e.root)
	if code != cliOK || !r.OK || r.Names[acctA] != "a@example.org" || r.Names[acctB] != "b@example.org" || len(r.Names) != 2 {
		t.Fatalf("code=%d res=%+v", code, r)
	}
	if exists(filepath.Join(e.app.ConfigDir, "accounts.json")) {
		t.Fatal("names must not write accounts.json")
	}
	// default root discovery (RootsFn) gives the same answer
	code, r = e.cli("names")
	if code != cliOK || r.Names[acctA] != "a@example.org" || r.Root != e.root {
		t.Fatalf("default root: code=%d res=%+v", code, r)
	}
}

func TestCLINamesRootNotCreatedYet(t *testing.T) {
	e := newEnv(t)
	writeIDB(t, e.base, acctA, "a@example.org")
	_ = os.RemoveAll(e.root) // fresh login: data folder exists, sessions folder not yet
	code, r := e.cli("names", "--root", e.root)
	if code != cliOK || r.Names[acctA] != "a@example.org" {
		t.Fatalf("code=%d res=%+v", code, r)
	}
}

func TestCLINamesEmptyAndBadArgs(t *testing.T) {
	e := newEnv(t)
	code, r := e.cli("names", "--root", e.root)
	if code != cliOK || !r.OK || len(r.Names) != 0 {
		t.Fatalf("empty: code=%d res=%+v", code, r)
	}
	if code, r = e.cli("names", "--root", filepath.Join(e.base, "elsewhere")); code != cliFatal || r.OK {
		t.Fatalf("bad root name: code=%d res=%+v", code, r)
	}
	if code, r = e.cli("names", "--root", filepath.Join(e.base, "nope", "claude-code-sessions")); code != cliFatal || r.OK {
		t.Fatalf("missing data folder: code=%d res=%+v", code, r)
	}
	if code, _ = e.cli("names", "--from", acctA); code != cliUsage {
		t.Fatalf("names with --from: code=%d", code)
	}
}
