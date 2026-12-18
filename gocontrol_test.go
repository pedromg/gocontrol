package main

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const theFile = "./test/gocontrol.json"

func TestInexistentJSONFile(t *testing.T) {
	if _, err := getRequestInfo("./test/not_existing_agocontrol.json"); err == nil {
		t.Error("expected an error for a missing file")
	}
}

func TestValidJSONFile(t *testing.T) {
	r, err := getRequestInfo(theFile)
	if err != nil {
		t.Fatal("JSON file load error:", err)
	}
	if r[0].URL != "example.com" || r[1].URL != "example.org" {
		t.Error("unmarshaled URLs wrong")
	}
	if !r[0].Secure || r[1].Secure {
		t.Error("unmarshaled Secure wrong")
	}
	if r[0].Type != "http" || r[0].Method != "GET" || r[0].Timeout != defaultTimeout {
		t.Errorf("defaults not applied: %+v", r[0])
	}
}

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"no url":         `[{"name":"x"}]`,
		"bad type":       `[{"type":"ping","url":"x"}]`,
		"tcp no port":    `[{"type":"tcp","url":"example.com"}]`,
		"email no smtp":  `[{"url":"x","email":true,"emailaddress":"a@b.c"}]`,
		"log no file":    `[{"url":"x","log":true}]`,
		"expect on HEAD": `[{"url":"x","method":"head","expect":"ok"}]`,
		"empty":          `[]`,
	}
	for name, j := range bad {
		if _, err := jsonToRequestinfo([]byte(j)); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

func TestScriptRuns(t *testing.T) {
	r, _ := getRequestInfo(theFile)
	dir := t.TempDir()
	for _, elem := range r {
		script, _ := filepath.Abs(elem.Script)
		cmdDir, _ := os.Getwd()
		os.Chdir(dir) // the scripts write .res files into the working dir
		out, err := execScript(context.Background(), RequestInfo{Script: script, ScriptTimeout: 5})
		os.Chdir(cmdDir)
		if err != nil || !strings.Contains(out, "Test.") {
			t.Errorf("script %s: out=%q err=%v", elem.Script, out, err)
		}
	}
}

func TestScriptTimeout(t *testing.T) {
	script := filepath.Join(t.TempDir(), "slow.sh")
	os.WriteFile(script, []byte("sleep 10\n"), 0700)
	start := time.Now()
	_, err := execScript(context.Background(), RequestInfo{Script: script, ScriptTimeout: 1})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout error, got %v", err)
	}
	if time.Since(start) > 8*time.Second {
		t.Error("script was not stopped in time")
	}
}

func httpCfg(t *testing.T, url string, extra func(*RequestInfo)) RequestInfo {
	t.Helper()
	c := RequestInfo{Name: "test", URL: url}
	if extra != nil {
		extra(&c)
	}
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHTTPChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Write([]byte(`{"status":"ok"}`))
		case "/error":
			w.WriteHeader(http.StatusBadGateway)
		case "/slow":
			time.Sleep(300 * time.Millisecond)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cases := []struct {
		name   string
		cfg    RequestInfo
		wantUp bool
	}{
		{"ok", httpCfg(t, srv.URL+"/ok", nil), true},
		{"5xx alerts by default", httpCfg(t, srv.URL+"/error", nil), false},
		{"404 alerts by default", httpCfg(t, srv.URL+"/missing", nil), false},
		{"listed codes only", httpCfg(t, srv.URL+"/missing", func(c *RequestInfo) { c.StatusCode = []int{500} }), true},
		{"expect found", httpCfg(t, srv.URL+"/ok", func(c *RequestInfo) { c.Expect = `"ok"` }), true},
		{"expect missing", httpCfg(t, srv.URL+"/ok", func(c *RequestInfo) { c.Expect = "healthy" }), false},
		{"too slow", httpCfg(t, srv.URL+"/slow", func(c *RequestInfo) { c.MaxLatency = 100 }), false},
		{"timeout", httpCfg(t, srv.URL+"/slow", func(c *RequestInfo) { c.Timeout = 1; c.MaxLatency = 0 }), true},
	}
	for _, tc := range cases {
		res := newWorker(tc.cfg).check(context.Background())
		if (res.err == nil) != tc.wantUp {
			t.Errorf("%s: wantUp=%v, got err=%v detail=%q", tc.name, tc.wantUp, res.err, res.detail)
		}
	}
}

func TestHTTPTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)

	start := time.Now()
	res := newWorker(httpCfg(t, srv.URL, func(c *RequestInfo) { c.Timeout = 1 })).check(context.Background())
	if res.err == nil {
		t.Fatal("expected a timeout error")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("timeout not enforced, took %s", time.Since(start))
	}
}

func TestHTTPNoLeakedConnections(t *testing.T) {
	var open int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("x", 10000)))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			atomic.AddInt64(&open, 1)
		case http.StateClosed, http.StateHijacked:
			atomic.AddInt64(&open, -1)
		}
	}
	srv.Start()
	defer srv.Close()

	w := newWorker(httpCfg(t, srv.URL, nil))
	for i := 0; i < 20; i++ {
		if res := w.check(context.Background()); res.err != nil {
			t.Fatal(res.err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := atomic.LoadInt64(&open); n > 1 {
		t.Errorf("%d connections still open after 20 checks", n)
	}
}

func TestTCPCheck(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	up := RequestInfo{Type: "tcp", URL: addr}
	up.normalize()
	if res := newWorker(up).check(context.Background()); res.err != nil {
		t.Errorf("open port reported down: %v", res.err)
	}
	ln.Close()
	if res := newWorker(up).check(context.Background()); res.err == nil {
		t.Error("closed port reported up")
	}
}

func TestMemoryCheck(t *testing.T) {
	f := filepath.Join(t.TempDir(), "meminfo")
	os.WriteFile(f, []byte("MemTotal:  4000000 kB\nMemFree:  100000 kB\nMemAvailable:  512000 kB\n"), 0600)
	if res := checkMemory(RequestInfo{MinFreeMB: 400}, f); res.err != nil {
		t.Errorf("500 MB available should pass a 400 MB minimum: %v", res.err)
	}
	if res := checkMemory(RequestInfo{MinFreeMB: 600}, f); res.err == nil {
		t.Error("500 MB available should fail a 600 MB minimum")
	}
}

// TestOutageLifecycle walks a service through down -> recovery and checks
// the alert cap, the delayed script and the recovery notice.
func TestOutageLifecycle(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "restart.sh")
	os.WriteFile(script, []byte("echo restarted >> "+marker+"\n"), 0700)
	logFile := filepath.Join(dir, "gocontrol.log")

	w := newWorker(httpCfg(t, srv.URL, func(c *RequestInfo) {
		c.MaxAlerts = 2
		c.DelayedBy = 1
		c.Script = script
		c.Log = true
		c.LogFile = logFile
	}))
	for i := 0; i < 5; i++ {
		w.tick(context.Background())
	}
	down.Store(false)
	w.tick(context.Background())

	ran, _ := os.ReadFile(marker)
	// DelayedBy=1: runs on failures 2 and 4.
	if n := strings.Count(string(ran), "restarted"); n != 2 {
		t.Errorf("script ran %d times, want 2", n)
	}
	logged, _ := os.ReadFile(logFile)
	if n := strings.Count(string(logged), " DOWN "); n != 2 {
		t.Errorf("%d DOWN alerts logged, want 2 (maxalerts):\n%s", n, logged)
	}
	if !strings.Contains(string(logged), " RECOVERED ") {
		t.Errorf("no recovery logged:\n%s", logged)
	}
	if w.failures != 0 || w.alertsSent != 0 {
		t.Error("counters not reset after recovery")
	}
}

func TestBuildMessage(t *testing.T) {
	cfg := RequestInfo{Name: "clinic", Type: "http", URL: "x", SMTPEmail: "from@x", EmailAddress: "a@x, b@x", SMTPHost: "smtp"}
	msg := string(buildMessage(cfg, "DOWN", "bad status 502"))
	if !strings.Contains(msg, "To: a@x, b@x\r\n") || !strings.Contains(msg, "Subject: gocontrol DOWN: clinic\r\n") {
		t.Errorf("headers wrong:\n%s", msg)
	}
	parts := strings.SplitN(msg, "\r\n\r\n", 2)
	body, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(parts[1], "\r\n", ""))
	if err != nil || !strings.Contains(string(body), "bad status 502") {
		t.Errorf("body wrong: %q %v", body, err)
	}
}

func at(hhmm string) time.Time {
	t, _ := time.Parse("2006-01-02 15:04", "2026-12-17 "+hhmm)
	return t
}

func TestQuietWindows(t *testing.T) {
	ws, err := parseQuiet("01:00-05:00, 22:30-00:15")
	if err != nil {
		t.Fatal(err)
	}
	c := RequestInfo{quiet: ws}
	for hhmm, want := range map[string]bool{
		"00:59": false, "01:00": true, "04:59": true, "05:00": false,
		"22:29": false, "22:30": true, "23:59": true, "00:00": true, "00:15": false, "12:00": false,
	} {
		if got := c.inQuiet(at(hhmm)); got != want {
			t.Errorf("%s: inQuiet=%v want %v", hhmm, got, want)
		}
	}
	for _, bad := range []string{"1-5", "01:00", "25:00-26:00", "03:00-03:00"} {
		if _, err := parseQuiet(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

// TestQuietHours: down during the night holds alerts and the script; still
// down after the window alerts at once and restarts after delayedby.
func TestQuietHours(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "restart.sh")
	os.WriteFile(script, []byte("echo restarted >> "+marker+"\n"), 0700)
	logFile := filepath.Join(dir, "gocontrol.log")

	w := newWorker(httpCfg(t, srv.URL, func(c *RequestInfo) {
		c.Quiet = "01:00-05:00"
		c.DelayedBy = 1
		c.Script = script
		c.Log = true
		c.LogFile = logFile
	}))
	clock := at("02:00")
	w.now = func() time.Time { return clock }
	tick := func(hhmm string) { clock = at(hhmm); w.tick(context.Background()) }

	for _, hhmm := range []string{"02:00", "03:00", "04:59"} {
		tick(hhmm)
	}
	logged, _ := os.ReadFile(logFile)
	if _, err := os.Stat(marker); err == nil || strings.Contains(string(logged), " DOWN ") {
		t.Fatalf("script or alert during quiet hours:\n%s", logged)
	}
	if strings.Count(string(logged), " QUIET ") != 1 {
		t.Errorf("want exactly one QUIET line:\n%s", logged)
	}

	tick("05:00") // first failure after the window: alert, no script yet
	logged, _ = os.ReadFile(logFile)
	if !strings.Contains(string(logged), "still down after quiet hours; down since 2026-12-17 02:00") {
		t.Errorf("first alert after quiet hours should say since when:\n%s", logged)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("script ran before delayedby")
	}
	tick("05:01") // second failure: script runs
	if _, err := os.Stat(marker); err != nil {
		t.Error("script did not run after quiet hours + delayedby")
	}

	// A night-only slowdown: logged as recovered, no alerts at all.
	down.Store(false)
	tick("05:02")
	down.Store(true)
	tick("02:00")
	down.Store(false)
	tick("03:30")
	logged, _ = os.ReadFile(logFile)
	if !strings.Contains(string(logged), "back up after 1h30m0s down during quiet hours") {
		t.Errorf("quiet-only outage recovery not logged:\n%s", logged)
	}
}

func TestTCPPortRange(t *testing.T) {
	var lns []net.Listener
	for i := 0; i < 3; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		lns = append(lns, ln)
	}
	cfg := RequestInfo{Type: "tcp", URL: "127.0.0.1:1"}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	cfg.addrs = []string{lns[0].Addr().String(), lns[1].Addr().String(), lns[2].Addr().String()}
	if res := newWorker(cfg).check(context.Background()); res.err != nil {
		t.Errorf("all open, got %v", res.err)
	}
	gone := lns[1].Addr().String()
	lns[1].Close()
	res := newWorker(cfg).check(context.Background())
	if res.err == nil || !strings.Contains(res.err.Error(), "1 of 3 ports not listening: "+gone) {
		t.Errorf("want the closed port named, got %v", res.err)
	}

	addrs, err := expandPorts("127.0.0.1:4000-4003")
	if err != nil || len(addrs) != 4 || addrs[3] != "127.0.0.1:4003" {
		t.Errorf("expandPorts: %v %v", addrs, err)
	}
	for _, bad := range []string{"localhost", "h:4003-4000", "h:0", "h:1-500", "h:x"} {
		if _, err := expandPorts(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}
