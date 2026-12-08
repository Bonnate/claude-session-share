package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	acctA = "aaaaaaaa-1111-4111-8111-111111111111"
	acctB = "bbbbbbbb-2222-4222-8222-222222222222"
	org1  = "11111111-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	org2  = "22222222-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sid1  = "cccccccc-3333-4333-8333-333333333333"
	sid2  = "dddddddd-4444-4444-8444-444444444444"
)

type env struct {
	t     *testing.T
	app   *App
	base  string // fake app data dir (config.json, IndexedDB)
	root  string
	trash string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := t.TempDir()
	e := &env{t: t, base: filepath.Join(d, "app"), trash: filepath.Join(d, "trash")}
	e.root = filepath.Join(e.base, "claude-code-sessions")
	if err := os.MkdirAll(e.root, 0o755); err != nil {
		t.Fatal(err)
	}
	e.app = &App{
		ConfigDir: filepath.Join(d, "cfg"), TrashDir: e.trash, Home: filepath.Join(d, "home"),
		RootsFn: func() []string { return []string{e.root} },
		Now:     func() time.Time { return time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC) },
	}
	return e
}

func (e *env) session(acct, org, id, title string, mtime time.Time) string {
	e.t.Helper()
	dir := filepath.Join(e.root, acct, org)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	p := filepath.Join(dir, "local_"+id+".json")
	body := `{"title":"` + title + `","cwd":"C:/x","lastActivityAt":1700000000000}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) setCurrent(id string) {
	e.t.Helper()
	cfg := `{"token":"SECRET","lastKnownAccountUuid": "` + id + `"}`
	if err := os.WriteFile(filepath.Join(e.base, "config.json"), []byte(cfg), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func TestDiscovery(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "one", t0)
	e.session(acctA, org2, sid1, "one", t0.Add(time.Hour))
	e.session(acctA, org1, sid2, "two", t0)
	e.session(acctB, org1, sid1, "one", t0)
	_ = os.MkdirAll(filepath.Join(e.root, "not-a-guid", org1), 0o755)
	_ = os.WriteFile(filepath.Join(e.root, "archived-sessions.idx"), []byte("x"), 0o644)
	e.setCurrent(acctB)
	accts, cur := e.app.Accounts(e.root)
	if cur != acctB || len(accts) != 2 {
		t.Fatalf("cur=%s accts=%v", cur, accts)
	}
	if !accts[0].Current || accts[0].ID != acctB {
		t.Fatalf("current should sort first: %v", accts)
	}
	for _, a := range accts {
		if a.ID == acctA && (a.Count != 2 || len(a.Orgs) != 2) {
			t.Fatalf("A: %+v", a)
		}
	}
	ss := e.app.Sessions(e.root, acctA)
	if len(ss) != 2 || ss[0].Title == "" || ss[0].Cwd != "C:/x" {
		t.Fatalf("sessions: %+v", ss)
	}
}

func TestDefaultRootNewest(t *testing.T) {
	d := t.TempDir()
	r1, r2 := filepath.Join(d, "r1"), filepath.Join(d, "r2")
	for _, r := range []string{r1, r2} {
		_ = os.MkdirAll(filepath.Join(r, acctA, org1), 0o755)
	}
	mk := func(r string, tm time.Time) {
		p := filepath.Join(r, acctA, org1, "local_"+sid1+".json")
		_ = os.WriteFile(p, []byte("{}"), 0o644)
		_ = os.Chtimes(p, tm, tm)
	}
	mk(r1, t0)
	mk(r2, t0.Add(time.Hour))
	if got := DefaultRoot([]string{r1, r2}); got != r2 {
		t.Fatalf("got %s", got)
	}
}

func TestCurrentAccountRegex(t *testing.T) {
	e := newEnv(t)
	if CurrentAccount(e.root) != "" {
		t.Fatal("expected empty without config")
	}
	e.setCurrent(acctA)
	if got := CurrentAccount(e.root); got != acctA {
		t.Fatalf("got %q", got)
	}
}

func TestExtractEmails(t *testing.T) {
	email := "user.name+x@example.com"
	var blob []byte
	blob = append(blob, 0x00, 0xFF, 0x80, 0x01)
	blob = append(blob, []byte(`uuid"$`+acctA+`"`)...)
	blob = append(blob, 0x22) // one arbitrary byte
	blob = append(blob, []byte(`email_address"`)...)
	blob = append(blob, byte(len(email)))
	blob = append(blob, []byte(email)...)
	blob = append(blob, 0xC3, 0xA9, 0x00)
	// invalid: not an email
	bad := "not-an-email-at-all"
	blob = append(blob, []byte(`uuid"$`+acctB+`"`)...)
	blob = append(blob, 0x22)
	blob = append(blob, []byte(`email_address"`)...)
	blob = append(blob, byte(len(bad)))
	blob = append(blob, []byte(bad)...)
	got := ExtractEmails(blob)
	if got[acctA] != email {
		t.Fatalf("got %v", got)
	}
	if _, ok := got[acctB]; ok {
		t.Fatalf("bad email accepted: %v", got)
	}
}

func TestDetectNamesFromIndexedDB(t *testing.T) {
	e := newEnv(t)
	idb := filepath.Join(e.base, "IndexedDB", "x.leveldb")
	_ = os.MkdirAll(idb, 0o755)
	email := "me@example.org"
	blob := []byte(`uuid"$` + acctA + `"` + "\x22" + `email_address"` + string([]byte{byte(len(email))}) + email)
	_ = os.WriteFile(filepath.Join(idb, "000003.log"), blob, 0o644)
	names := map[string]string{acctB: "keep"}
	if !e.app.DetectNames(e.root, names) || names[acctA] != email || names[acctB] != "keep" {
		t.Fatalf("names=%v", names)
	}
	// existing name is not overwritten
	names[acctA] = "mine"
	e.app.DetectNames(e.root, names)
	if names[acctA] != "mine" {
		t.Fatal("overwrote existing name")
	}
}

func TestMoveCopiesToAllOrgs(t *testing.T) {
	e := newEnv(t)
	src := e.session(acctA, org1, sid1, "one", t0)
	e.session(acctB, org1, sid2, "other", t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org2), 0o755)
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 1 || len(res.Errors) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, org := range []string{org1, org2} {
		p := filepath.Join(e.root, acctB, org, "local_"+sid1+".json")
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("missing in %s", org)
		}
		if !st.ModTime().Equal(t0) {
			t.Fatalf("mtime not preserved: %v", st.ModTime())
		}
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("source must remain when not removing")
	}
	if matches, _ := filepath.Glob(filepath.Join(e.root, acctB, "*", "*.share-tmp")); len(matches) != 0 {
		t.Fatalf("temp left: %v", matches)
	}
}

func TestMoveCreatesOrgWhenTargetEmpty(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "one", t0)
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !exists(filepath.Join(e.root, acctB, org1, "local_"+sid1+".json")) {
		t.Fatal("org folder structure not copied")
	}
}

func TestMoveRemovesTombstoneWithBackup(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "one", t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	tomb := filepath.Join(e.root, acctB, org1, "deleted_"+sid1)
	_ = os.WriteFile(tomb, []byte("1700000000000"), 0o644)
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if exists(tomb) {
		t.Fatal("tombstone still present")
	}
	bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "deleted_"+sid1+".*.undeleted"))
	if len(bk) != 1 {
		t.Fatalf("tombstone backup missing: %v", bk)
	}
	if b, _ := os.ReadFile(bk[0]); string(b) != "1700000000000" {
		t.Fatalf("backup content: %q", b)
	}
}

func TestMoveRemoveFrom(t *testing.T) {
	e := newEnv(t)
	p1 := e.session(acctA, org1, sid1, "one", t0)
	p2 := e.session(acctA, org2, sid1, "one", t0)
	res, err := e.mv(acctA, acctB, []string{sid1}, true, false)
	if err != nil || res.Moved != 1 || res.Removed != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, p := range []string{p1, p2} {
		if exists(p) {
			t.Fatalf("source not removed: %s", p)
		}
	}
	for _, org := range []string{org1, org2} {
		m := filepath.Join(e.root, acctA, org, "deleted_"+sid1)
		b, err := os.ReadFile(m)
		if err != nil || string(b) != strconv.FormatInt(time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC).UnixMilli(), 10) {
			t.Fatalf("marker %s: %q %v", org, b, err)
		}
	}
	bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_"+sid1+".json.*.removed"))
	if len(bk) != 2 {
		t.Fatalf("source backups: %v", bk)
	}
	if !exists(filepath.Join(e.root, acctB, org1, "local_"+sid1+".json")) {
		t.Fatal("not copied to target")
	}
	log, _ := os.ReadFile(filepath.Join(e.app.ConfigDir, "move.log"))
	if !strings.Contains(string(log), sid1) {
		t.Fatal("log missing id")
	}
}

const sid3 = "eeeeeeee-5555-4555-8555-555555555555"

func TestMoveClearTo(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "picked", t0)
	o1 := e.session(acctB, org1, sid2, "other", t0)
	o2 := e.session(acctB, org2, sid2, "other", t0)
	o3 := e.session(acctB, org1, sid3, "other3", t0)
	res, err := e.mv(acctA, acctB, []string{sid1}, false, true)
	if err != nil || res.Moved != 1 || res.Cleared != 2 || len(res.Errors) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, p := range []string{o1, o2, o3} {
		if exists(p) {
			t.Fatalf("not cleared: %s", p)
		}
	}
	for _, m := range []string{
		filepath.Join(e.root, acctB, org1, "deleted_"+sid2),
		filepath.Join(e.root, acctB, org2, "deleted_"+sid2),
		filepath.Join(e.root, acctB, org1, "deleted_"+sid3),
	} {
		if !exists(m) {
			t.Fatalf("tombstone missing: %s", m)
		}
	}
	bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_*.json.*.removed"))
	if len(bk) != 3 {
		t.Fatalf("backups: %v", bk)
	}
	for _, org := range []string{org1, org2} {
		if !exists(filepath.Join(e.root, acctB, org, "local_"+sid1+".json")) {
			t.Fatalf("picked missing in %s", org)
		}
		if exists(filepath.Join(e.root, acctB, org, "deleted_"+sid1)) {
			t.Fatalf("picked tombstoned in %s", org)
		}
	}
	if got := e.app.Sessions(e.root, acctB); len(got) != 1 || got[0].ID != sid1 {
		t.Fatalf("To sessions: %+v", got)
	}
	log, _ := os.ReadFile(filepath.Join(e.app.ConfigDir, "move.log"))
	if !strings.Contains(string(log), "cleared=2") {
		t.Fatalf("log: %s", log)
	}
}

func TestMoveNoClearKeepsOthers(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "picked", t0)
	o := e.session(acctB, org1, sid2, "other", t0)
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 1 || res.Cleared != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !exists(o) || exists(filepath.Join(e.root, acctB, org1, "deleted_"+sid2)) {
		t.Fatal("other To session touched")
	}
}

func TestMoveClearSkippedOnCopyFailure(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "picked", t0)
	o := e.session(acctB, org1, sid2, "other", t0)
	// sid3 is not in From: copy fails for a picked id, so To must not be cleared.
	res, err := e.mv(acctA, acctB, []string{sid1, sid3}, false, true)
	if err != nil || res.Moved != 1 || res.Cleared != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !exists(o) || exists(filepath.Join(e.root, acctB, org1, "deleted_"+sid2)) {
		t.Fatal("To cleared despite copy failure")
	}
	found := false
	for _, m := range res.Errors {
		if strings.Contains(m, "skipped emptying To") {
			found = true
		}
	}
	if !found {
		t.Fatalf("errors: %v", res.Errors)
	}
	// only a missing id: nothing copied at all
	res, _ = e.mv(acctA, acctB, []string{sid3}, false, true)
	if res.Cleared != 0 || !exists(o) {
		t.Fatalf("res=%+v", res)
	}
}

func TestMoveSameAccountRejected(t *testing.T) {
	e := newEnv(t)
	p := e.session(acctA, org1, sid1, "one", t0)
	if _, err := e.mv(acctA, acctA, []string{sid1}, true, false); err == nil {
		t.Fatal("expected error")
	}
	if !exists(p) || exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) {
		t.Fatal("data changed")
	}
	// via HTTP too
	s := NewServer(e.app, "tok", "127.0.0.1:1")
	req := httptest.NewRequest("POST", "/api/move", strings.NewReader(`{"root":"`+strings.ReplaceAll(e.root, `\`, `\\`)+`","from":"`+acctA+`","to":"`+acctA+`","ids":["`+sid1+`"],"removeFrom":true}`))
	req.Host = "127.0.0.1:1"
	req.Header.Set("X-Token", "tok")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestDeleteAccount(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "one", t0)
	e.session(acctB, org1, sid2, "two", t0)
	e.setCurrent(acctA)
	_ = e.app.SaveNames(map[string]string{acctA: "a@x.com", acctB: "b@x.com"})
	if _, err := e.app.DeleteAccount(e.root, acctA); err == nil {
		t.Fatal("current account must be refused")
	}
	if !exists(filepath.Join(e.root, acctA)) {
		t.Fatal("current account folder touched")
	}
	to, err := e.app.DeleteAccount(e.root, acctB)
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(e.root, acctB)) {
		t.Fatal("folder still present")
	}
	if !strings.HasPrefix(to, e.trash) || !exists(filepath.Join(to, org1, "local_"+sid2+".json")) {
		t.Fatalf("trash=%s", to)
	}
	if _, ok := e.app.ReadNames()[acctB]; ok {
		t.Fatal("name not removed")
	}
	if e.app.ReadNames()[acctA] == "" {
		t.Fatal("other name lost")
	}
}

func TestTrimBackups(t *testing.T) {
	e := newEnv(t)
	old := filepath.Join(e.app.ConfigDir, "backup", "20261101")
	fresh := filepath.Join(e.app.ConfigDir, "backup", "20261112")
	_ = os.MkdirAll(old, 0o755)
	_ = os.MkdirAll(fresh, 0o755)
	_ = os.WriteFile(filepath.Join(old, "f"), []byte("x"), 0o644)
	e.app.TrimBackups()
	if exists(old) || !exists(fresh) {
		t.Fatal("trim wrong")
	}
	if !exists(filepath.Join(e.trash, "backup-20261101", "f")) {
		t.Fatal("not in trash")
	}
}

func TestServerTokenAndHost(t *testing.T) {
	e := newEnv(t)
	s := NewServer(e.app, "tok", "127.0.0.1:5")
	do := func(host, tok string) int {
		req := httptest.NewRequest("GET", "/api/state", nil)
		req.Host = host
		if tok != "" {
			req.Header.Set("X-Token", tok)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if do("127.0.0.1:5", "") != 403 || do("127.0.0.1:5", "bad") != 403 || do("evil.com", "tok") != 403 {
		t.Fatal("guard failed")
	}
	if do("127.0.0.1:5", "tok") != 200 {
		t.Fatal("valid request refused")
	}
}

func TestImportExeNames(t *testing.T) {
	e := newEnv(t)
	e.app.ExeDir = filepath.Join(t.TempDir(), "exe")
	_ = os.MkdirAll(e.app.ExeDir, 0o755)
	_ = os.WriteFile(filepath.Join(e.app.ExeDir, "accounts.json"), []byte(`{"`+acctA+`":"old","`+acctB+`":"b"}`), 0o644)
	_ = e.app.SaveNames(map[string]string{acctA: "keep"})
	e.app.ImportExeNames()
	n := e.app.ReadNames()
	if n[acctA] != "keep" || n[acctB] != "b" {
		t.Fatalf("%v", n)
	}
}

// ---------- safety tests (2026-11-25 incident and its guards) ----------

var (
	nowT   = time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	day5   = nowT.Add(-5 * 24 * time.Hour)
	hour2  = nowT.Add(-2 * time.Hour)
	min5   = nowT.Add(-5 * time.Minute)
	trNew  = "11111111-0000-4000-8000-0000000000aa"
	trOld  = "22222222-0000-4000-8000-0000000000bb"
	sidMgr = "1e353c62-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

// sess writes a session json with a cliSessionId and lastActivityAt.
func (e *env) sess(acct, org, id, title, cli string, last int64, mtime time.Time) string {
	e.t.Helper()
	dir := filepath.Join(e.root, acct, org)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	p := filepath.Join(dir, "local_"+id+".json")
	body := `{"sessionId":"local_` + id + `","title":"` + title + `","cwd":"C:/x","cliSessionId":"` + cli + `","lastActivityAt":` + strconv.FormatInt(last, 10) + `}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) transcript(cli string, size int, mtime time.Time) {
	e.t.Helper()
	dir := filepath.Join(e.app.Home, ".claude", "projects", "proj")
	_ = os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, cli+".jsonl")
	if err := os.WriteFile(p, []byte(strings.Repeat("x", size)), 0o644); err != nil {
		e.t.Fatal(err)
	}
	_ = os.Chtimes(p, mtime, mtime)
}

// mv runs Move; for move house it supplies the correct confirm number (what the UI box would hold).
func (e *env) mv(from, to string, ids []string, rm, clr bool) (MoveResult, error) {
	req := MoveReq{Root: e.root, From: from, To: to, IDs: ids, RemoveFrom: rm, ClearTo: clr}
	if clr {
		p, _ := e.app.Plan(req)
		n := 0
		for _, c := range p.Clear {
			if c.Action == "remove" {
				n++
			}
		}
		req.Confirm = &n
	}
	return e.app.Move(req)
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func logText(e *env) string {
	b, _ := os.ReadFile(filepath.Join(e.app.ConfigDir, "move.log"))
	return string(b)
}

// snapshot maps every file under dir to its content, to prove "nothing changed".
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			m[p] = string(b)
		}
		return nil
	})
	return m
}

func sameSnap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// incident builds the 2026-11-25 situation: A (From) has today's copy, B (To, logged in) has the same
// session id in another org folder pointing at a 5-day-old transcript, plus 15 other sessions.
func incident(e *env) (srcA, oldB string, others []string) {
	e.setCurrent(acctB)
	e.transcript("tr-today", 4000, nowT.Add(-time.Hour))
	e.transcript("tr-5days", 900, day5)
	srcA = e.sess(acctA, org1, sidMgr, "管理员", "tr-today", ms(nowT.Add(-time.Hour)), nowT.Add(-time.Hour))
	oldB = e.sess(acctB, org2, sidMgr, "管理员", "tr-5days", ms(day5), day5)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	for i := 0; i < 15; i++ {
		id := fmt.Sprintf("%08x-7777-4777-8777-777777777777", i+1)
		mt := day5
		if i < 3 {
			mt = hour2 // active within 24 h
		}
		others = append(others, e.sess(acctB, org1, id, fmt.Sprintf("other%d", i), "", ms(mt), mt))
	}
	return
}

func TestIncidentExact(t *testing.T) {
	e := newEnv(t)
	e.app.Home = filepath.Join(t.TempDir(), "home")
	srcA, oldB, others := incident(e)
	oldBytes := readFile(t, oldB)
	before := snapshot(t, e.root)

	// move house + remove from From without the confirm number: refused, nothing at all changes.
	req := MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sidMgr}, RemoveFrom: true, ClearTo: true}
	if _, err := e.app.Move(req); err == nil {
		t.Fatal("clearTo without confirm must be refused")
	}
	wrong := 3
	req.Confirm = &wrong
	if _, err := e.app.Move(req); err == nil {
		t.Fatal("wrong confirm number must be refused")
	}
	if !sameSnap(before, snapshot(t, e.root)) {
		t.Fatal("refused move changed files")
	}

	// Plan: 12 old sessions removable, 3 active <24h need a tick, none live.
	p, err := e.app.Plan(req)
	if err != nil {
		t.Fatal(err)
	}
	rem, recent := 0, 0
	for _, c := range p.Clear {
		switch c.Action {
		case "remove":
			rem++
		case "recent":
			recent++
		}
	}
	if rem != 12 || recent != 3 {
		t.Fatalf("clear plan remove=%d recent=%d", rem, recent)
	}
	if len(p.Items) != 1 || p.Items[0].Status != "conflict" || !p.Items[0].FromNewer {
		t.Fatalf("plan item: %+v", p.Items)
	}
	it := p.Items[0]
	if !it.From.Transcript.Exists || it.From.Transcript.Size != 4000 || len(it.To) != 1 || !it.To[0].Transcript.Exists || it.To[0].Transcript.Size != 900 || it.To[0].Cli != "tr-5days" {
		t.Fatalf("both sides must show transcript info: %+v", it)
	}

	// Confirm with the right number.
	n := 12
	req.Confirm = &n
	res, err := e.app.Move(req)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(res.Imported) != 1 || res.Imported[0].From != sidMgr {
		t.Fatalf("imported: %+v", res.Imported)
	}
	// The stale B copy is untouched (never overwritten or merged).
	if readFile(t, oldB) != oldBytes {
		t.Fatal("B's existing copy was modified")
	}
	// Today's transcript is reachable from B in EVERY org folder, and no copy of the same id was altered.
	nid := res.Imported[0].New
	for _, org := range []string{org1, org2} {
		c, _, err := e.app.readCopy(filepath.Join(e.root, acctB, org, "local_"+nid+".json"), org)
		if err != nil || c.Cli != "tr-today" || !strings.HasSuffix(c.Title, " (imported)") {
			t.Fatalf("org %s: %+v err=%v", org[:4], c, err)
		}
	}
	// From removed only after the To copies verified.
	if exists(srcA) || !exists(filepath.Join(e.root, acctA, org1, "deleted_"+sidMgr)) {
		t.Fatal("From should be removed + tombstoned after verified import")
	}
	// 12 removed, the 3 active ones remain (not ticked).
	removed := 0
	for i, p := range others {
		if exists(p) {
			if i >= 3 {
				t.Fatalf("old session %d should be removed", i)
			}
		} else {
			removed++
		}
	}
	if removed != 12 || res.Cleared != 12 {
		t.Fatalf("removed=%d cleared=%d", removed, res.Cleared)
	}
	// No B session points at an older transcript than today's for this conversation: every session titled
	// 管理员 reachable in B at the newest activity points at tr-today.
	best := ""
	var bestLast int64
	for _, s := range e.app.Sessions(e.root, acctB) {
		if strings.HasPrefix(s.Title, "管理员") && s.Last > bestLast {
			bestLast, best = s.Last, s.ID
		}
	}
	if best != nid {
		t.Fatalf("newest 管理员 in B = %s, want imported %s", best, nid)
	}
	// Everything is logged with full paths and cliSessionIds.
	lg := logText(e)
	for _, want := range []string{"start", srcA, "tr-today", "tr-5days", oldB, "conflict", "import id=", "remove ", "backup ", "tombstone=", "result moved=1"} {
		if !strings.Contains(lg, want) {
			t.Fatalf("log missing %q:\n%s", want, lg)
		}
	}
}

func TestOverwriteUpdatesEveryOrg(t *testing.T) {
	e := newEnv(t)
	e.app.Home = filepath.Join(t.TempDir(), "home")
	incident(e)
	// B holds the id in two orgs with different content.
	e.sess(acctB, org1, sidMgr, "管理员", "tr-mid", ms(day5.Add(time.Hour)), day5)
	req := MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sidMgr}, Resolve: map[string]string{sidMgr: "overwrite"}}
	res, err := e.app.Move(req)
	if err != nil || res.Moved != 1 || len(res.Imported) != 0 || len(res.Errors) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, org := range []string{org1, org2} {
		c, _, _ := e.app.readCopy(filepath.Join(e.root, acctB, org, "local_"+sidMgr+".json"), org)
		if c.Cli != "tr-today" {
			t.Fatalf("stale copy left in %s: %s", org[:4], c.Cli)
		}
	}
	bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "local_"+sidMgr+".json.*.replaced"))
	if len(bk) != 2 {
		t.Fatalf("replaced backups: %v", bk)
	}
}

func TestOverwriteRefusedWhenFromNotNewer(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "from", "tr-a", ms(day5), day5)
	dst := e.sess(acctB, org1, sid1, "to", "tr-b", ms(nowT.Add(-time.Hour)), nowT.Add(-time.Hour))
	before := readFile(t, dst)
	res, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, RemoveFrom: true, Resolve: map[string]string{sid1: "overwrite"}})
	if err != nil || res.Moved != 0 || len(res.Notes) == 0 || !strings.Contains(res.Notes[0], "Overwrite refused") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if readFile(t, dst) != before {
		t.Fatal("overwritten although From is older")
	}
	if !exists(filepath.Join(e.root, acctA, org1, "local_"+sid1+".json")) {
		t.Fatal("From removed although nothing was delivered")
	}
}

func TestConflictDefaultsToNewIDAndNeverOverwrites(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "原本 é", "tr-a", ms(nowT.Add(-time.Hour)), nowT.Add(-time.Hour))
	dst := e.sess(acctB, org1, sid1, "接收方", "tr-b", ms(day5), day5)
	before := readFile(t, dst)
	// same lastActivityAt but different cli id is also a conflict
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 1 || len(res.Imported) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if readFile(t, dst) != before {
		t.Fatal("existing To copy modified")
	}
	nid := res.Imported[0].New
	raw := readFile(t, filepath.Join(e.root, acctB, org1, "local_"+nid+".json"))
	if !strings.Contains(raw, `"title":"原本 é (imported)"`) || !strings.Contains(raw, `"sessionId":"local_`+nid+`"`) || !strings.Contains(raw, `"cliSessionId":"tr-a"`) {
		t.Fatalf("imported json: %s", raw)
	}
	// second run does not import again
	res, _ = e.mv(acctA, acctB, []string{sid1}, false, false)
	if len(res.Imported) != 0 || res.Moved != 0 {
		t.Fatalf("duplicate import: %+v", res)
	}
	// skip choice does nothing
	e2 := newEnv(t)
	e2.sess(acctA, org1, sid1, "a", "tr-a", 5, t0)
	e2.sess(acctB, org1, sid1, "b", "tr-b", 6, t0)
	r2, _ := e2.app.Move(MoveReq{Root: e2.root, From: acctA, To: acctB, IDs: []string{sid1}, RemoveFrom: true, Resolve: map[string]string{sid1: "skip"}})
	if r2.Moved != 0 || len(r2.Imported) != 0 || r2.Removed != 0 || !exists(filepath.Join(e2.root, acctA, org1, "local_"+sid1+".json")) {
		t.Fatalf("skip: %+v", r2)
	}
}

func TestDifferentLastActivitySameCliIsConflict(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "a", "tr-a", 2000, t0)
	e.sess(acctB, org1, sid1, "b", "tr-a", 1000, t0)
	p, _ := e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}})
	if p.Items[0].Status != "conflict" {
		t.Fatalf("%+v", p.Items[0])
	}
	e.sess(acctB, org1, sid1, "b", "tr-a", 2000, t0)
	p, _ = e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}})
	if p.Items[0].Status != "same" {
		t.Fatalf("%+v", p.Items[0])
	}
}

func TestLiveToSessionNeverOverwritten(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctB)
	e.sess(acctA, org1, sid1, "from", "tr-a", ms(nowT.Add(-time.Minute)), nowT.Add(-time.Hour))
	dst := e.sess(acctB, org1, sid1, "live", "tr-b", ms(nowT.Add(-2*time.Hour)), min5) // modified 5 min ago
	before := readFile(t, dst)
	res, _ := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, Resolve: map[string]string{sid1: "overwrite"}})
	if res.Moved != 0 || len(res.Notes) == 0 || !strings.Contains(res.Notes[0], "in use") {
		t.Fatalf("res=%+v", res)
	}
	if readFile(t, dst) != before {
		t.Fatal("live To session overwritten")
	}
	p, _ := e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}})
	if p.Items[0].CanOverwrite || !p.Items[0].ToLive {
		t.Fatalf("plan must forbid overwrite: %+v", p.Items[0])
	}
	// Not the logged-in account: same file age is fine.
	e.setCurrent(acctA)
	res, _ = e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, Resolve: map[string]string{sid1: "overwrite"}})
	if res.Moved != 1 {
		t.Fatalf("non-live overwrite should work: %+v", res)
	}
}

func TestLiveFromSessionKept(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctA)
	src := e.sess(acctA, org1, sid1, "live", "tr-a", ms(min5), min5)
	old := e.sess(acctA, org1, sid2, "old", "tr-c", ms(day5), day5)
	res, err := e.mv(acctA, acctB, []string{sid1, sid2}, true, false)
	if err != nil || res.Moved != 2 || res.Removed != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !exists(src) || exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) {
		t.Fatal("live From session touched")
	}
	if exists(old) {
		t.Fatal("old From session should be removed")
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "Kept in From") {
		t.Fatalf("notes: %v", res.Notes)
	}
	if !strings.Contains(logText(e), "keep from") {
		t.Fatal("skip not logged")
	}
}

func TestLiveToSessionNotCleared(t *testing.T) {
	e := newEnv(t)
	e.setCurrent(acctB)
	e.sess(acctA, org1, sid1, "picked", "tr-a", 5, t0)
	live := e.sess(acctB, org1, sid2, "live", "tr-b", 5, min5)
	old := e.sess(acctB, org1, sid3, "old", "tr-c", 5, day5)
	p, _ := e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true})
	acts := map[string]string{}
	for _, c := range p.Clear {
		acts[c.ID] = c.Action
	}
	if acts[sid2] != "live" || acts[sid3] != "remove" {
		t.Fatalf("acts=%v", acts)
	}
	// Even if a client force-ticks the live one and types a count that includes it, it stays.
	two := 2
	if _, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true, Confirm: &two, Force24h: []string{sid2}}); err == nil {
		t.Fatal("count including a live session must be refused")
	}
	if !exists(live) {
		t.Fatal("live session removed")
	}
	one := 1
	res, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true, Confirm: &one, Force24h: []string{sid2}})
	if err != nil || res.Cleared != 1 || exists(old) || !exists(live) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestClearRecentNeedsIndividualTick(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "picked", "tr-a", 5, t0)
	recent := e.sess(acctB, org1, sid2, "recent", "tr-b", ms(hour2), hour2)
	old := e.sess(acctB, org1, sid3, "old", "tr-c", 5, day5)
	one := 1
	res, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true, Confirm: &one})
	if err != nil || res.Cleared != 1 || !exists(recent) || exists(old) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "24 hours") {
		t.Fatalf("notes=%v", res.Notes)
	}
	// ticked: count includes it
	e.sess(acctB, org1, sid3, "old2", "tr-c", 5, day5)
	two := 2
	res, err = e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true, Confirm: &two, Force24h: []string{sid2}})
	if err != nil || res.Cleared != 2 || exists(recent) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// typing 1 while one is ticked is refused
	e.sess(acctB, org1, sid2, "recent", "tr-b", ms(hour2), hour2)
	before := snapshot(t, e.root)
	if _, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true, Confirm: &two, Force24h: []string{sid2}}); err == nil {
		t.Fatal("count mismatch accepted")
	}
	if !sameSnap(before, snapshot(t, e.root)) {
		t.Fatal("mismatch changed files")
	}
}

func TestRemoveFromKeepsSourceWhenToNotVerified(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "tr-a", 5, t0)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org1), 0o755)
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org2), 0o755)
	// a directory where org2's tombstone would be makes the copy to org2 fail
	_ = os.MkdirAll(filepath.Join(e.root, acctB, org2, "deleted_"+sid1), 0o755)
	res, err := e.mv(acctA, acctB, []string{sid1}, true, false)
	if err != nil || res.Removed != 0 || len(res.Errors) == 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !exists(src) || exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) {
		t.Fatal("From removed although To was not complete in every org")
	}
	// healthy case: both orgs get the copy, then From goes
	e2 := newEnv(t)
	s2 := e2.sess(acctA, org1, sid1, "one", "tr-a", 5, t0)
	_ = os.MkdirAll(filepath.Join(e2.root, acctB, org1), 0o755)
	_ = os.MkdirAll(filepath.Join(e2.root, acctB, org2), 0o755)
	res, _ = e2.mv(acctA, acctB, []string{sid1}, true, false)
	if res.Removed != 1 || exists(s2) || !exists(filepath.Join(e2.root, acctB, org1, "local_"+sid1+".json")) || !exists(filepath.Join(e2.root, acctB, org2, "local_"+sid1+".json")) {
		t.Fatalf("res=%+v", res)
	}
}

func TestMoveAbortsWhenLogUnwritable(t *testing.T) {
	e := newEnv(t)
	src := e.sess(acctA, org1, sid1, "one", "tr-a", 5, t0)
	blocker := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(blocker, []byte("x"), 0o644)
	e.app.ConfigDir = filepath.Join(blocker, "cfg") // cannot be created
	before := snapshot(t, e.root)
	if _, err := e.mv(acctA, acctB, []string{sid1}, true, false); err == nil {
		t.Fatal("must not run unlogged")
	}
	if !exists(src) || !sameSnap(before, snapshot(t, e.root)) {
		t.Fatal("changed files without a log")
	}
}

func TestEveryActionIsLogged(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "a", "tr-a", ms(nowT.Add(-time.Hour)), nowT.Add(-time.Hour))
	dst := e.sess(acctB, org1, sid1, "b", "tr-b", ms(day5), day5)
	tomb := filepath.Join(e.root, acctB, org1, "deleted_"+sid2)
	e.sess(acctA, org1, sid2, "two", "tr-two", 5, t0)
	_ = os.WriteFile(tomb, []byte("1"), 0o644)
	if _, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1, sid2}, RemoveFrom: true, Resolve: map[string]string{sid1: "overwrite"}}); err != nil {
		t.Fatal(err)
	}
	lg := logText(e)
	for _, want := range []string{"start", "pick id=" + sid1, "conflict id=" + sid1, "replace " + dst, "old_cli=tr-b new_cli=tr-a", "backup ", "why=replaced", "why=undeleted", "untombstone " + tomb, "copy ", "verify id=", "remove ", "tombstone=", "result moved=2"} {
		if !strings.Contains(lg, want) {
			t.Fatalf("log missing %q:\n%s", want, lg)
		}
	}
}

// ---------- undo ----------

func TestRestoreRunRoundTrip(t *testing.T) {
	e := newEnv(t)
	srcA := e.sess(acctA, org1, sid1, "a", "tr-a", ms(nowT.Add(-time.Hour)), nowT.Add(-time.Hour))
	bOld := e.sess(acctB, org1, sid1, "b", "tr-b", ms(day5), day5)
	oldB := readFile(t, bOld)
	srcBytes := readFile(t, srcA)
	res, err := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, RemoveFrom: true, Resolve: map[string]string{sid1: "overwrite"}})
	if err != nil || res.Moved != 1 || res.Removed != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	runs := e.app.ListRuns()
	if len(runs) != 1 || runs[0].Counts["removed"] != 1 || runs[0].Counts["replaced"] != 1 || runs[0].Key != res.Run {
		t.Fatalf("runs: %+v", runs)
	}
	if !strings.HasPrefix(runs[0].Time, "2026-11-13 ") {
		t.Fatalf("time %q", runs[0].Time)
	}
	files := func() int {
		return len(snapshot(t, e.app.ConfigDir)) + len(snapshot(t, e.root)) + len(snapshot(t, e.trash))
	}
	e.app.Now = func() time.Time { return nowT.Add(time.Hour) }
	plan, _ := e.app.RestorePlan(e.root, runs[0].Key)
	st := map[string]string{}
	for _, it := range plan {
		st[it.Why] = it.Status
	}
	if st["removed"] != "restore" || st["replaced"] != "restore" {
		t.Fatalf("plan: %+v", st)
	}
	n0 := files()
	rr, err := e.app.Restore(e.root, runs[0].Key, nil)
	if err != nil || rr.Restored != 2 || rr.Trashed != 1 || len(rr.Errors) != 0 {
		t.Fatalf("rr=%+v err=%v", rr, err)
	}
	if readFile(t, srcA) != srcBytes || readFile(t, bOld) != oldB {
		t.Fatal("files not put back")
	}
	if exists(filepath.Join(e.root, acctA, org1, "deleted_"+sid1)) {
		t.Fatal("tombstone left in place")
	}
	if !exists(filepath.Join(e.trash, "tombstone-"+acctA[:8]+"-"+sid1)) {
		t.Fatal("tombstone not in trash")
	}
	if files() < n0 {
		t.Fatalf("restore deleted something: %d -> %d", n0, files())
	}
	// what the restore replaced is backed up, and the restore itself is logged
	if bk, _ := filepath.Glob(filepath.Join(e.app.ConfigDir, "backup", "*", "*", "*.restoredover")); len(bk) != 1 {
		t.Fatalf("restoredover backups: %v", bk)
	}
	lg := logText(e)
	for _, want := range []string{"start restore", "restore " + srcA, "-> trash", "result restored=2"} {
		if !strings.Contains(lg, want) {
			t.Fatalf("log missing %q:\n%s", want, lg)
		}
	}
	// restoring again is a no-op
	rr, _ = e.app.Restore(e.root, runs[0].Key, nil)
	if rr.Restored != 0 || len(rr.Errors) != 0 {
		t.Fatalf("second restore: %+v", rr)
	}
}

func TestRestoreNeverOverwritesNewerLive(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "a", "tr-a", ms(day5), day5)
	res, _ := e.mv(acctA, acctB, []string{sid1}, true, false)
	// A later, a different live session with the same id appears in A (e.g. the user worked on).
	live := e.sess(acctA, org1, sid1, "later", "tr-later", ms(nowT.Add(time.Hour)), nowT.Add(time.Hour))
	e.app.Now = func() time.Time { return nowT.Add(2 * time.Hour) }
	liveBytes := readFile(t, live)
	plan, _ := e.app.RestorePlan(e.root, res.Run)
	var it RestoreItem
	for _, x := range plan {
		if x.Why == "removed" {
			it = x
		}
	}
	if it.Status != "conflict" || it.CanOverwrite || it.Live == nil || it.Backup == nil || it.Live.Cli != "tr-later" || it.Backup.Cli != "tr-a" {
		t.Fatalf("item: %+v", it)
	}
	rr, err := e.app.Restore(e.root, res.Run, map[string]string{it.Ref: "overwrite"})
	if err != nil || rr.Restored != 0 || rr.Skipped == 0 {
		t.Fatalf("overwrite of a newer live file must be refused: %+v err=%v", rr, err)
	}
	if readFile(t, live) != liveBytes {
		t.Fatal("newer live file overwritten")
	}
	// default: imported as a new session
	rr, err = e.app.Restore(e.root, res.Run, nil)
	if err != nil || rr.Imported != 1 || readFile(t, live) != liveBytes {
		t.Fatalf("rr=%+v err=%v", rr, err)
	}
	found := false
	for _, s := range e.app.Sessions(e.root, acctA) {
		if s.Title == "a (imported)" {
			found = true
		}
	}
	if !found {
		t.Fatal("restored copy not imported as new")
	}
}

func TestRestoreLiveProtected(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "a", "tr-a", ms(day5), day5)
	e.sess(acctB, org1, sid1, "b", "tr-b", ms(day5.Add(-time.Hour)), day5)
	res, _ := e.app.Move(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, Resolve: map[string]string{sid1: "overwrite"}})
	e.setCurrent(acctB) // the run's output (mtime preserved from From = 5 days) ... now make it fresh
	p := filepath.Join(e.root, acctB, org1, "local_"+sid1+".json")
	_ = os.Chtimes(p, min5, min5)
	plan, _ := e.app.RestorePlan(e.root, res.Run)
	for _, it := range plan {
		if it.Why == "replaced" && (it.Status == "live" || it.Status == "conflict") {
			if it.CanOverwrite || it.Status == "restore" {
				t.Fatal("live file must not be overwritable")
			}
			liveBytes := readFile(t, p)
			rr, _ := e.app.Restore(e.root, res.Run, map[string]string{it.Ref: "overwrite"})
			if rr.Restored != 0 || readFile(t, p) != liveBytes {
				t.Fatalf("restored over a live file: %+v", rr)
			}
			return
		}
	}
	t.Fatalf("expected live/conflict for a live file: %+v", plan)
}

// Regression: move house to an account with no sessions sent "clear": null and the UI crashed
// with "plan.clear is not iterable".
func TestPlanClearEmptyToIsArray(t *testing.T) {
	e := newEnv(t)
	e.session(acctA, org1, sid1, "s1", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	p, err := e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}, ClearTo: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"clear":[]`) {
		t.Fatalf("clear must be [] not null: %s", b)
	}
}

// Titles written by earlier versions carry a Korean import suffix: they must still count as imported.
func TestLegacyImportSuffixStillRecognised(t *testing.T) {
	e := newEnv(t)
	e.sess(acctA, org1, sid1, "a", "tr-a", ms(day5), day5)
	e.sess(acctB, org1, sid1, "b", "tr-b", ms(day5), day5)
	e.sess(acctB, org1, sid2, "a (\uac00\uc838\uc634)", "tr-a", ms(day5), day5)
	p, err := e.app.Plan(MoveReq{Root: e.root, From: acctA, To: acctB, IDs: []string{sid1}})
	if err != nil || p.Items[0].Status != "imported" || p.Items[0].NewID != sid2 {
		t.Fatalf("plan=%+v err=%v", p.Items, err)
	}
	res, err := e.mv(acctA, acctB, []string{sid1}, false, false)
	if err != nil || res.Moved != 0 || len(res.Imported) != 0 || len(res.Errors) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}
