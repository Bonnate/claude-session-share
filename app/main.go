package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

type Server struct {
	app      *App
	token    string
	host     string
	lastPing atomic.Int64 // unix nano; 0 = none yet
	started  time.Time
	quit     chan struct{}
}

func NewServer(app *App, token, host string) *Server {
	return &Server{app: app, token: token, host: host, started: time.Now(), quit: make(chan struct{})}
}

func (s *Server) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		tok := r.Header.Get("X-Token")
		if tok == "" {
			tok = r.URL.Query().Get("t")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.guard(func(w http.ResponseWriter, r *http.Request) {
		b, _ := webFS.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	}))
	mux.HandleFunc("GET /api/state", s.guard(s.handleState))
	mux.HandleFunc("GET /api/sessions", s.guard(s.handleSessions))
	mux.HandleFunc("POST /api/plan", s.guard(s.handlePlan))
	mux.HandleFunc("POST /api/move", s.guard(s.handleMove))
	mux.HandleFunc("GET /api/runs", s.guard(s.handleRuns))
	mux.HandleFunc("POST /api/restore-plan", s.guard(s.handleRestorePlan))
	mux.HandleFunc("POST /api/restore", s.guard(s.handleRestore))
	mux.HandleFunc("POST /api/rename", s.guard(s.handleRename))
	mux.HandleFunc("POST /api/delete-account", s.guard(s.handleDeleteAccount))
	mux.HandleFunc("POST /api/ping", s.guard(func(w http.ResponseWriter, r *http.Request) {
		s.lastPing.Store(time.Now().UnixNano())
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /api/quit", s.guard(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		go func() {
			time.Sleep(200 * time.Millisecond)
			s.shutdown()
		}()
	}))
	return mux
}

func (s *Server) shutdown() {
	select {
	case <-s.quit:
	default:
		close(s.quit)
	}
}

func (s *Server) rootParam(r *http.Request, w http.ResponseWriter, v string) (string, bool) {
	if err := s.app.validRoot(v); err != nil {
		fail(w, http.StatusBadRequest, err)
		return "", false
	}
	return v, true
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	roots := s.app.Roots()
	if len(roots) == 0 {
		writeJSON(w, 200, map[string]any{"roots": []string{}, "root": "", "accounts": []Account{}})
		return
	}
	root := r.URL.Query().Get("root")
	if root == "" {
		root = DefaultRoot(roots)
	}
	if root, ok := s.rootParam(r, w, root); ok {
		names := s.app.ReadNames()
		if s.app.DetectNames(root, names) {
			if err := s.app.SaveNames(names); err != nil {
				s.app.Logf("save names failed: %v", err)
			}
		}
		accts, cur := s.app.Accounts(root)
		writeJSON(w, 200, map[string]any{"roots": roots, "root": root, "current": cur, "accounts": accts})
	}
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	root, ok := s.rootParam(r, w, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	acct := r.URL.Query().Get("account")
	if !guidRx.MatchString(acct) {
		fail(w, 400, errors.New("invalid account id"))
		return
	}
	writeJSON(w, 200, map[string]any{"sessions": s.app.Sessions(root, acct)})
}

func (s *Server) busyCode(err error) int {
	if errors.Is(err, ErrBusy) {
		return 409
	}
	return 400
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	var req MoveReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	res, err := s.app.Move(req)
	if err != nil {
		fail(w, s.busyCode(err), err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	var req MoveReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	p, err := s.app.Plan(req)
	if err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"runs": s.app.ListRuns()})
}

type restoreReq struct {
	Root    string            `json:"root"`
	Key     string            `json:"key"`
	Resolve map[string]string `json:"resolve"`
}

func (s *Server) handleRestorePlan(w http.ResponseWriter, r *http.Request) {
	var req restoreReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	items, err := s.app.RestorePlan(req.Root, req.Key)
	if err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	var req restoreReq
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	res, err := s.app.Restore(req.Root, req.Key, req.Resolve)
	if err != nil {
		fail(w, s.busyCode(err), err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	if err := s.app.Rename(req.ID, req.Name); err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Root string `json:"root"`
		ID   string `json:"id"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req) != nil {
		fail(w, 400, errors.New("invalid request"))
		return
	}
	to, err := s.app.DeleteAccount(req.Root, req.ID)
	if err != nil {
		code := 400
		if errors.Is(err, ErrBusy) {
			code = 409
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, 200, map[string]string{"trash": to})
}

// watchdog quits ~15 s after heartbeats stop (60 s grace for the first one).
func (s *Server) watchdog() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
			last := s.lastPing.Load()
			if last == 0 {
				if time.Since(s.started) > 60*time.Second {
					s.app.Logf("exit: no page connected")
					s.shutdown()
				}
			} else if time.Since(time.Unix(0, last)) > 15*time.Second {
				s.app.Logf("exit: heartbeat lost")
				s.shutdown()
			}
		}
	}
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}

func run() error {
	app, err := NewApp()
	if err != nil {
		return err
	}
	app.ImportExeNames()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	tb := make([]byte, 16)
	if _, err := rand.Read(tb); err != nil {
		return err
	}
	token := hex.EncodeToString(tb)
	host := ln.Addr().String()
	s := NewServer(app, token, host)
	url := fmt.Sprintf("http://%s/?t=%s", host, token)
	if len(os.Args) > 1 && os.Args[1] == "--no-browser" {
		fmt.Println(url) // diagnostics only; the GUI build has no console, so also log it
		app.Logf("diagnostic url: %s", url)
	} else if err := openBrowser(url); err != nil {
		app.Logf("open browser failed: %v url=%s", err, url)
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go s.watchdog()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.Logf("serve error: %v", err)
			s.shutdown()
		}
	}()
	<-s.quit
	_ = srv.Close()
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--cli" {
		os.Exit(runCLI(os.Args[2:], nil))
	}
	if err := run(); err != nil {
		if app, e := NewApp(); e == nil {
			app.Logf("fatal: %v", err)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
