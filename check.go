package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxBodyBytes caps how much of a response body is read.
const maxBodyBytes = 1 << 20

// result is the outcome of one check. err != nil means the target is down.
type result struct {
	err         error
	detail      string
	certWarning string
}

type worker struct {
	cfg          RequestInfo
	client       *http.Client
	failures     int // consecutive failed checks
	alertsSent   int // alerts sent during the current outage
	lastCertWarn time.Time
	quietSince   time.Time // set while down during quiet hours
	now          func() time.Time
}

func newWorker(cfg RequestInfo) *worker {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// A fresh connection per check, so a dead backend is not hidden by a
	// pooled connection, and no idle connections pile up between checks.
	tr.DisableKeepAlives = true
	return &worker{cfg: cfg, client: &http.Client{Transport: tr}, now: time.Now}
}

func startWorker(ctx context.Context, cfg RequestInfo, wg *sync.WaitGroup) {
	defer wg.Done()
	w := newWorker(cfg)
	log.Printf("[%s] monitoring %s every %ds", cfg.Name, cfg.target(), cfg.Interval)
	for {
		w.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(cfg.Interval) * time.Second):
		}
	}
}

// tick runs one check and handles alerts, recovery and the recovery script.
func (w *worker) tick(ctx context.Context) {
	res := w.check(ctx)
	if ctx.Err() != nil {
		return // shutting down; the failure is ours, not the target's
	}

	now := w.now()
	quiet := w.cfg.inQuiet(now)

	if res.certWarning != "" && !quiet && now.Sub(w.lastCertWarn) > 24*time.Hour {
		w.lastCertWarn = now
		log.Printf("[%s] WARNING %s", w.cfg.Name, res.certWarning)
		notify(w.cfg, "WARNING", res.certWarning)
	}

	if res.err == nil {
		w.recovered(now, res)
		return
	}

	if quiet {
		// Hold alerts and the script; the failure count is frozen too, so
		// after the window delayedby starts again from the first failure.
		if w.quietSince.IsZero() {
			w.quietSince = now
			msg := fmt.Sprintf("%v (quiet hours: alerts and script on hold)", res.err)
			if w.cfg.Log {
				writeLog(w.cfg, "QUIET", msg)
			}
		}
		log.Printf("[%s] DOWN (quiet hours) %v", w.cfg.Name, res.err)
		return
	}

	w.failures++
	msg := fmt.Sprintf("%v (failed check %d in a row)", res.err, w.failures)
	if !w.quietSince.IsZero() {
		msg += fmt.Sprintf("\nstill down after quiet hours; down since %s", w.quietSince.Format("2006-01-02 15:04"))
		w.quietSince = time.Time{}
	}
	log.Printf("[%s] DOWN %s", w.cfg.Name, msg)

	if w.shouldRunScript() {
		out, err := execScript(ctx, w.cfg)
		scriptMsg := fmt.Sprintf("ran %s: ", w.cfg.Script)
		if err != nil {
			scriptMsg += "FAILED: " + err.Error()
		} else {
			scriptMsg += "ok"
		}
		if out != "" {
			scriptMsg += "\noutput: " + out
		}
		log.Printf("[%s] SCRIPT %s", w.cfg.Name, scriptMsg)
		if w.cfg.Log {
			writeLog(w.cfg, "SCRIPT", scriptMsg)
		}
		msg += "\n" + scriptMsg
	}

	if w.alertsSent < w.cfg.MaxAlerts {
		w.alertsSent++
		if w.alertsSent == w.cfg.MaxAlerts {
			msg += "\n(last alert until the service recovers)"
		}
		notify(w.cfg, "DOWN", msg)
	}
}

func (w *worker) recovered(now time.Time, res result) {
	switch {
	case w.failures > 0:
		msg := fmt.Sprintf("back up after %d failed checks (%s)", w.failures, res.detail)
		log.Printf("[%s] RECOVERED %s", w.cfg.Name, msg)
		if w.alertsSent > 0 {
			notify(w.cfg, "RECOVERED", msg)
		}
	case !w.quietSince.IsZero():
		msg := fmt.Sprintf("back up after %s down during quiet hours (%s)",
			now.Sub(w.quietSince).Round(time.Minute), res.detail)
		log.Printf("[%s] RECOVERED %s", w.cfg.Name, msg)
		if w.cfg.Log {
			writeLog(w.cfg, "RECOVERED", msg)
		}
	}
	w.failures, w.alertsSent = 0, 0
	w.quietSince = time.Time{}
}

// shouldRunScript runs the script once more than DelayedBy checks have failed
// in a row, then again every DelayedBy+1 failures while it stays down.
func (w *worker) shouldRunScript() bool {
	if w.cfg.Script == "" {
		return false
	}
	n := w.failures - w.cfg.DelayedBy
	return n >= 1 && (n-1)%(w.cfg.DelayedBy+1) == 0
}

func (w *worker) check(ctx context.Context) result {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(w.cfg.Timeout)*time.Second)
	defer cancel()
	switch w.cfg.Type {
	case "tcp":
		return w.checkTCP(ctx)
	case "memory":
		return checkMemory(w.cfg, "/proc/meminfo")
	default:
		return w.checkHTTP(ctx)
	}
}

func (c RequestInfo) target() string {
	switch c.Type {
	case "http":
		if strings.Contains(c.URL, "://") {
			return c.URL
		}
		if c.Secure {
			return "https://" + c.URL
		}
		return "http://" + c.URL
	case "memory":
		return "local memory"
	default:
		return c.URL
	}
}

func (w *worker) checkHTTP(ctx context.Context) result {
	req, err := http.NewRequestWithContext(ctx, w.cfg.Method, w.cfg.target(), nil)
	if err != nil {
		return result{err: err}
	}
	req.Header.Set("User-Agent", "gocontrol")

	start := time.Now()
	resp, err := w.client.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()

	var body []byte
	if w.cfg.Expect != "" {
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	} else {
		_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyBytes))
	}
	latency := time.Since(start)
	if err != nil {
		return result{err: fmt.Errorf("%s, reading body: %w", resp.Status, err)}
	}

	res := result{
		detail:      fmt.Sprintf("%s in %s", resp.Status, latency.Round(time.Millisecond)),
		certWarning: w.certWarning(resp),
	}
	switch {
	case w.badStatus(resp.StatusCode):
		res.err = fmt.Errorf("bad status %s", resp.Status)
	case w.cfg.Expect != "" && !bytes.Contains(body, []byte(w.cfg.Expect)):
		res.err = fmt.Errorf("%s but the response does not contain %q", resp.Status, w.cfg.Expect)
	default:
		res.err = w.latencyError(latency)
	}
	return res
}

// badStatus: with statuscode listed, only those codes alert; without it,
// any 4xx or 5xx alerts.
func (w *worker) badStatus(code int) bool {
	if len(w.cfg.StatusCode) == 0 {
		return code >= 400
	}
	for _, sc := range w.cfg.StatusCode {
		if sc == code {
			return true
		}
	}
	return false
}

func (w *worker) latencyError(d time.Duration) error {
	if w.cfg.MaxLatency > 0 && d > time.Duration(w.cfg.MaxLatency)*time.Millisecond {
		return fmt.Errorf("slow response: %s (limit %dms)", d.Round(time.Millisecond), w.cfg.MaxLatency)
	}
	return nil
}

func (w *worker) certWarning(resp *http.Response) string {
	if w.cfg.CertWarnDays <= 0 || resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return ""
	}
	exp := resp.TLS.PeerCertificates[0].NotAfter
	left := time.Until(exp)
	if left > time.Duration(w.cfg.CertWarnDays)*24*time.Hour {
		return ""
	}
	return fmt.Sprintf("TLS certificate expires on %s (%d days left)", exp.Format("2006-01-02"), int(left.Hours()/24))
}

// checkTCP checks that every port in the check's range is listening.
func (w *worker) checkTCP(ctx context.Context) result {
	var d net.Dialer
	var closed []string
	var slowest time.Duration
	for _, addr := range w.cfg.addrs {
		start := time.Now()
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Err != nil {
				err = opErr.Err
			}
			closed = append(closed, fmt.Sprintf("%s (%v)", addr, err))
			continue
		}
		conn.Close()
		slowest = max(slowest, time.Since(start))
	}
	if len(closed) > 0 {
		return result{err: fmt.Errorf("%d of %d ports not listening: %s",
			len(closed), len(w.cfg.addrs), strings.Join(closed, ", "))}
	}
	return result{
		detail: fmt.Sprintf("%d port(s) open, slowest connect %s", len(w.cfg.addrs), slowest.Round(time.Millisecond)),
		err:    w.latencyError(slowest),
	}
}

func checkMemory(cfg RequestInfo, meminfo string) result {
	avail, err := memAvailableMB(meminfo)
	if err != nil {
		return result{err: err}
	}
	if avail < cfg.MinFreeMB {
		return result{err: fmt.Errorf("low memory: %d MB available (minimum %d MB)", avail, cfg.MinFreeMB)}
	}
	return result{detail: fmt.Sprintf("%d MB available", avail)}
}

// memAvailableMB reads MemAvailable from a /proc/meminfo style file.
func memAvailableMB(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, err := strconv.Atoi(fields[1])
			if err != nil {
				return 0, fmt.Errorf("parsing MemAvailable: %w", err)
			}
			return kb / 1024, nil
		}
	}
	if err := s.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("MemAvailable not found in %s", path)
}

// execScript runs the recovery script with a time limit and returns its
// output, trimmed to a readable size.
func execScript(ctx context.Context, cfg RequestInfo) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.ScriptTimeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", cfg.Script)
	// A script that starts a daemon in the background can leave our output
	// pipe open; stop waiting for it shortly after the script itself exits.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("timed out after %ds", cfg.ScriptTimeout)
	}
	text := strings.TrimSpace(string(out))
	if len(text) > 1000 {
		text = text[:1000] + "…"
	}
	return text, err
}
