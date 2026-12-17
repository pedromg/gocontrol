package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

const (
	defaultInterval      = 60  // seconds between checks
	defaultTimeout       = 10  // seconds before a check is considered failed
	defaultMaxAlerts     = 3   // alerts per outage before going silent
	defaultScriptTimeout = 120 // seconds a recovery script may run
)

// RequestInfo contains the configuration of one monitored target.
type RequestInfo struct {
	Name string
	// Type of check: "http" (default), "tcp" or "memory".
	Type string
	// http: host[:port][/path] (or a full URL with scheme). tcp: host:port.
	URL    string
	Secure bool
	// HTTP method, default GET.
	Method     string
	Interval   int
	Timeout    int
	StatusCode []int
	// Text that must appear in the HTTP response body.
	Expect string
	// Maximum acceptable response time in milliseconds (0 = no limit).
	MaxLatency int
	// Warn when the TLS certificate expires within this many days (0 = off).
	CertWarnDays int
	// memory: alert when MemAvailable drops below this many MB.
	MinFreeMB     int
	MaxAlerts     int
	Script        string
	ScriptTimeout int
	DelayedBy     int
	Email         bool
	SMTPHost      string
	SMTPPort      int
	SMTPEmail     string
	SMTPUsername  string
	SMTPPassword  string
	// One address, or several separated by commas.
	EmailAddress string
	Log          bool
	LogFile      string
	// Daily windows ("01:00-05:00", comma separated, server local time)
	// during which failures are logged but no alerts are sent and no script runs.
	Quiet string

	quiet []window // parsed Quiet
	addrs []string // tcp: addresses to dial, from URL
}

func jsonToRequestinfo(j []byte) ([]RequestInfo, error) {
	var r []RequestInfo
	if err := json.Unmarshal(j, &r); err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, errors.New("no checks configured")
	}
	for i := range r {
		if err := r[i].normalize(); err != nil {
			return nil, fmt.Errorf("entry %d (%q): %w", i+1, r[i].Name, err)
		}
	}
	return r, nil
}

func getRequestInfo(f string) ([]RequestInfo, error) {
	b, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}
	return jsonToRequestinfo(b)
}

// normalize validates the entry and fills in defaults.
func (c *RequestInfo) normalize() error {
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	if c.Type == "" {
		c.Type = "http"
	}
	switch c.Type {
	case "http":
		if c.URL == "" {
			return errors.New("url is required")
		}
		c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
		if c.Method == "" {
			c.Method = "GET"
		}
		if c.Expect != "" && c.Method == "HEAD" {
			return errors.New("expect needs a response body; it cannot be used with method HEAD")
		}
	case "tcp":
		addrs, err := expandPorts(c.URL)
		if err != nil {
			return err
		}
		c.addrs = addrs
	case "memory":
		if runtime.GOOS != "linux" {
			return errors.New("memory checks are only supported on Linux")
		}
		if c.MinFreeMB <= 0 {
			return errors.New("memory checks need minfreemb > 0")
		}
	default:
		return fmt.Errorf("unknown type %q (use http, tcp or memory)", c.Type)
	}
	if c.Name == "" {
		c.Name = c.Type + " " + c.URL
	}
	if c.Interval <= 0 {
		c.Interval = defaultInterval
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.MaxAlerts <= 0 {
		c.MaxAlerts = defaultMaxAlerts
	}
	if c.ScriptTimeout <= 0 {
		c.ScriptTimeout = defaultScriptTimeout
	}
	if c.DelayedBy < 0 {
		c.DelayedBy = 0
	}
	if c.Email && (c.SMTPHost == "" || c.SMTPPort == 0 || c.SMTPEmail == "" || c.EmailAddress == "") {
		return errors.New("email is on but smtphost, smtpport, smtpemail or emailaddress is missing")
	}
	if c.Log && c.LogFile == "" {
		return errors.New("log is on but logfile is missing")
	}
	quiet, err := parseQuiet(c.Quiet)
	if err != nil {
		return err
	}
	c.quiet = quiet
	return nil
}

func main() {
	configPath := flag.String("config", "./files/gocontrol.json", "path to the JSON configuration file")
	once := flag.Bool("once", false, "run every check once, print the results and exit (no alerts, no scripts)")
	flag.Parse()

	checks, err := getRequestInfo(*configPath)
	if err != nil {
		log.Fatalf("loading %s: %v", *configPath, err)
	}
	log.Printf("loaded %d checks from %s", len(checks), *configPath)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		failed := false
		for _, c := range checks {
			w := newWorker(c)
			res := w.check(ctx)
			status := "OK  "
			msg := res.detail
			if res.err != nil {
				status, msg, failed = "FAIL", res.err.Error(), true
			}
			fmt.Printf("%s %-30s %s\n", status, c.Name, msg)
			if res.certWarning != "" {
				fmt.Printf("WARN %-30s %s\n", c.Name, res.certWarning)
			}
		}
		if failed {
			os.Exit(1)
		}
		return
	}

	var wg sync.WaitGroup
	for _, c := range checks {
		wg.Add(1)
		go startWorker(ctx, c, &wg)
	}
	wg.Wait()
	log.Print("shutting down, waiting for pending emails")
	pendingEmails.Wait()
}
