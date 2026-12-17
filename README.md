gocontrol
=========

Small Go service that checks whether apps are up, alerts by email and log file, and runs a recovery script (for example a restart) when they stay down. No dependencies beyond the Go standard library.

### Run

```
$ go build -o gocontrol .
$ ./gocontrol -config /etc/gocontrol.json        # monitor until SIGINT/SIGTERM
$ ./gocontrol -config /etc/gocontrol.json -once  # run every check once, print results, exit 1 if any failed
```

`-once` sends no alerts and runs no scripts: use it to test a new config.

### Check types

| `type` | What it checks | `url` |
|---|---|---|
| `http` (default) | Request succeeds within `timeout`, status is acceptable, body contains `expect`, answers within `maxlatency`. Optionally warns when the TLS certificate is about to expire. | `host[:port][/path]`, or a full URL with scheme |
| `tcp` | Something is listening on the port, or on every port of a range. Use a range for clustered apps so one check (and one restart) covers all workers. | `host:port` or `host:first-last` |
| `memory` | Available memory (`MemAvailable` in `/proc/meminfo`) is at least `minfreemb`. Linux only, and only checks the machine gocontrol runs on. | not used |

### Configuration example

```json
[
	{"name": "myapp web",
	"url": "myapp.example.com/health",
	"secure": true,
	"interval": 60,
	"timeout": 10,
	"expect": "ok",
	"quiet": "01:00-05:00",
	"maxlatency": 3000,
	"certwarndays": 14,
	"maxalerts": 3,
	"script": "/opt/gocontrol/restart_myapp.sh",
	"scripttimeout": 120,
	"delayedby": 2,
	"email": true,
	"smtphost": "smtp.example.com",
	"smtpport": 587,
	"smtpemail": "gocontrol@example.com",
	"smtpusername": "gocontrol",
	"smtppassword": "secret",
	"emailaddress": "ops@example.com, oncall@example.com",
	"log": true,
	"logfile": "/var/log/gocontrol.log"},

	{"name": "myapp worker ports",
	"type": "tcp",
	"url": "127.0.0.1:4000-4003",
	"interval": 30,
	"delayedby": 1,
	"script": "/opt/gocontrol/restart_myapp.sh",
	"log": true,
	"logfile": "/var/log/gocontrol.log"},

	{"name": "myapp memory",
	"type": "memory",
	"minfreemb": 300,
	"interval": 30,
	"maxalerts": 2,
	"log": true,
	"logfile": "/var/log/gocontrol.log"}
]
```

### Behaviour

- A check **fails** on a connection error or timeout, a bad status, a missing `expect` text, or a response slower than `maxlatency`.
- Each failure is logged to stdout. The first `maxalerts` failures of an outage are also written to `logfile` and emailed (`DOWN`); after that it stays silent until the service is back.
- When it recovers after alerts were sent, a `RECOVERED` alert is sent and the counters reset.
- The `script` runs (via `sh`) once more than `delayedby` checks have failed in a row, then again every `delayedby + 1` failures while it stays down. It is stopped after `scripttimeout` seconds. Its result and output are logged and included in that check's alert.
- During `quiet` hours a failing check is only logged: no alerts, no script, and the failure count is frozen. The log file gets one `QUIET` line when it starts failing, and a `RECOVERED` line with how long it lasted if it comes back before the window ends. If it is still down when the window ends, the first alert goes out immediately (saying since when it has been down) and the script runs after `delayedby` more failures.
- A TLS certificate expiring within `certwarndays` sends a `WARNING` at most once a day; it doesn't count as down and doesn't run the script.

### Configuration fields

-	__name__: (string) name for this check.
-	__type__: (string) `http` (default), `tcp` or `memory`.
-	__url__: (string) the address to monitor; see the table above.
-	__secure__: (bool) https instead of http, when `url` has no scheme.
-	__method__: (string) HTTP method, default `GET`.
-	__interval__: (int) seconds between checks, default 60.
-	__timeout__: (int) seconds before a check counts as failed, default 10.
-	__statuscode__: ([]int) status codes that count as down; list them all, not the family. If empty or omitted, any 4xx or 5xx counts as down.
-	__expect__: (string) text the response body must contain.
-	__maxlatency__: (int) slowest acceptable response in milliseconds; 0 = no limit.
-	__certwarndays__: (int) warn when the TLS certificate expires within this many days; 0 = off.
-	__minfreemb__: (int) `memory` checks: minimum available memory in MB.
-	__maxalerts__: (int) alerts per outage, default 3.
-	__script__: (string) recovery script to run via `sh`.
-	__scripttimeout__: (int) seconds the script may run, default 120.
-	__delayedby__: (int) failed checks to tolerate before running the script; 0 = on the first failure.
-	__email__: (bool) send alerts by email.
-	__smtphost__ / __smtpport__: (string / int) SMTP server. STARTTLS is used when offered.
-	__smtpemail__: (string) sender address.
-	__smtpusername__ / __smtppassword__: (string) SMTP auth.
-	__emailaddress__: (string) recipient(s), comma separated.
-	__log__: (bool) append alerts to a log file.
-	__logfile__: (string) path of that file.
-	__quiet__: (string) daily windows when failures don't alert or run the script, e.g. `"01:00-05:00"` or `"01:00-05:00, 22:30-23:00"`. Windows can cross midnight. Uses the server's local time zone (often UTC on cloud servers).

The config holds SMTP credentials: keep it readable only by the user running gocontrol (`chmod 600`).

### Cross compile

```
$ GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o gocontrol.linux .
```
