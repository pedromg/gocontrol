package main

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// window is a daily time range in minutes since midnight. end < start means
// it wraps past midnight (e.g. 22:00-02:00).
type window struct{ start, end int }

func (w window) contains(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	if w.start < w.end {
		return m >= w.start && m < w.end
	}
	return m >= w.start || m < w.end
}

// parseQuiet parses "HH:MM-HH:MM", several separated by commas.
func parseQuiet(s string) ([]window, error) {
	var ws []window
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		from, to, ok := strings.Cut(part, "-")
		if !ok {
			return nil, fmt.Errorf("quiet window %q: want HH:MM-HH:MM", part)
		}
		start, err := parseClock(from)
		if err != nil {
			return nil, fmt.Errorf("quiet window %q: %w", part, err)
		}
		end, err := parseClock(to)
		if err != nil {
			return nil, fmt.Errorf("quiet window %q: %w", part, err)
		}
		if start == end {
			return nil, fmt.Errorf("quiet window %q is empty", part)
		}
		ws = append(ws, window{start, end})
	}
	return ws, nil
}

func parseClock(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("bad time %q, want HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (c RequestInfo) inQuiet(t time.Time) bool {
	for _, w := range c.quiet {
		if w.contains(t) {
			return true
		}
	}
	return false
}

// expandPorts turns "host:4000-4003" into one address per port; a single
// port gives a single address.
func expandPorts(u string) ([]string, error) {
	host, port, err := net.SplitHostPort(u)
	if err != nil {
		return nil, fmt.Errorf("tcp checks need url as host:port or host:first-last: %w", err)
	}
	from, to, isRange := strings.Cut(port, "-")
	if !isRange {
		to = from
	}
	first, err1 := strconv.Atoi(from)
	last, err2 := strconv.Atoi(to)
	if err1 != nil || err2 != nil || first < 1 || last > 65535 || first > last {
		return nil, fmt.Errorf("bad port or port range %q", port)
	}
	if last-first >= 100 {
		return nil, fmt.Errorf("port range %q is too large (max 100 ports)", port)
	}
	var addrs []string
	for p := first; p <= last; p++ {
		addrs = append(addrs, net.JoinHostPort(host, strconv.Itoa(p)))
	}
	return addrs, nil
}
