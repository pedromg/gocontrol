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

An app running 4 workers on ports 4000-4003 behind a reverse proxy, with gocontrol on the same server:

```json
[
	{"name": "myapp workers",
	"type": "tcp",
	"url": "127.0.0.1:4000-4003",
	"interval": 30,
	"timeout": 5,
	"delayedby": 2,
	"maxalerts": 10,
	"script": "/home/deploy/scripts/restart_myapp.sh",
	"scripttimeout": 150,
	"email": true,
	"smtphost": "smtp.example.com",
	"smtpport": 587,
	"smtpemail": "gocontrol@example.com",
	"smtpusername": "gocontrol@example.com",
	"smtppassword": "secret",
	"emailaddress": "ops@example.com, oncall@example.com",
	"log": true,
	"logfile": "/home/deploy/gocontrol/gocontrol.log"},

	{"name": "myapp worker 4000",
	"url": "127.0.0.1:4000/login",
	"interval": 60,
	"timeout": 15,
	"delayedby": 2,
	"maxalerts": 2,
	"quiet": "01:00-05:00",
	"script": "/home/deploy/scripts/restart_myapp.sh",
	"scripttimeout": 150,
	"log": true,
	"logfile": "/home/deploy/gocontrol/gocontrol.log"},

	{"name": "myapp public site",
	"url": "myapp.example.com/health",
	"secure": true,
	"expect": "ok",
	"maxlatency": 5000,
	"certwarndays": 14,
	"quiet": "01:00-05:00",
	"log": true,
	"logfile": "/home/deploy/gocontrol/gocontrol.log"},

	{"name": "myapp memory",
	"type": "memory",
	"minfreemb": 200,
	"interval": 60,
	"quiet": "01:00-05:00",
	"maxalerts": 2,
	"log": true,
	"logfile": "/home/deploy/gocontrol/gocontrol.log"}
]
```

(Email settings are left out of the last three for brevity; each check carries its own. Repeat the worker check for 4001-4003.)

- **workers** (`tcp`, the whole port range): catches a crashed worker, or one that came back on another port, and runs the restart script. No quiet hours, so it also restarts at night and starts the app at boot.
- **worker 400x** (`http` straight to one worker, bypassing the proxy): catches a worker that still listens but no longer answers. It runs the same script, which decides what to restart.
- **public site**: alerts only, no script. It tests the proxy and HTTPS end to end and warns before the certificate expires. Some setups refuse requests a server makes to its own public address; if this check gets a status the outside world doesn't, run it from another machine.
- **memory**: an early warning only.

One gocontrol can watch several apps: put all their checks in one config. `http` checks can watch any URL, but `tcp`, `memory` and scripts act only on the machine gocontrol runs on.

### Behaviour

- A check **fails** on a connection error or timeout, a bad status, a missing `expect` text, or a response slower than `maxlatency`. `http` checks follow redirects and judge the final response.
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

The config holds SMTP credentials: keep it readable only by the user running gocontrol (`chmod 600`), and out of version control.

### Running as a service (systemd)

`/etc/systemd/system/gocontrol.service`:

```ini
[Unit]
Description=gocontrol
After=network-online.target
Wants=network-online.target

[Service]
User=deploy
Group=deploy
WorkingDirectory=/home/deploy/gocontrol
ExecStart=/home/deploy/gocontrol/gocontrol -config /home/deploy/gocontrol/files/gocontrol.json
Restart=always
RestartSec=5
# Apps started by a recovery script run inside this service. Without this,
# stopping or restarting gocontrol would also kill them.
KillMode=process

[Install]
WantedBy=multi-user.target
```

```
$ sudo systemctl daemon-reload
$ sudo systemctl enable --now gocontrol
$ journalctl -u gocontrol -f
```

Run it as the user that owns the app, not root, so that restarted apps run as that user too. Use absolute paths everywhere in the config: relative paths depend on the folder gocontrol was started from.

**Starting apps at boot.** With a `tcp` check and a restart script, gocontrol also starts the app after a reboot: the ports are closed, so after `delayedby + 1` checks it runs the script. Remove any other boot-time start (crontab `@reboot`, `/etc/rc.local`, another service), or two starts will race for the same ports. Make `interval × (delayedby + 1)` longer than the app takes to start, or have the script wait until the app is up (below).

### Writing a recovery script

gocontrol runs `sh <script>` with no arguments, under the environment of the service. Lessons from production:

- **It is `sh`, not bash**: on many Linux distributions that is `dash`. Check with `sh -n script` and avoid bash-only syntax.
- **The environment is minimal.** systemd services get a short `PATH` and no login shell, so rvm, rbenv, nvm and anything set in `~/.profile` (including variables the app needs) are missing. Start the app through a login shell, e.g. `bash -lc 'cd /path/to/app && exec bundle exec ...'`, and keep the rest of the script to system commands. Don't put version-manager folders at the front of `PATH`: they can shadow system commands. Test the script the way systemd runs it:
  `env -i HOME=/home/deploy PATH=/usr/bin:/bin sh restart_myapp.sh`
- **Detach what you start**, or the script never finishes and is killed at `scripttimeout`: `setsid nohup ... < /dev/null >> app.log 2>&1 &`.
- **Wait for the app** to listen before exiting, so gocontrol doesn't run the script again while the app is still booting. Exit 0 when it is up, non-zero when not: the alert then says the restart FAILED.
- **Print short, useful output**: it goes into the alert email. Showing what listens where before restarting (`ss -ltnp`) and free memory makes the email useful for finding the cause.
- **Match processes precisely.** `pkill -f name` matches full command lines, including the shell running the script if its path contains `name`. Prefer a pattern anchored on the app's process title, and only kill processes of the app's user.
- **Stop gently first**: `TERM`, wait, then `KILL` what is left. For clustered apps, stop the master/spawner before the workers, or it may start new workers while you stop them.
- **Several checks can run the script at once** (e.g. a `tcp` check and a per-worker `http` check). Take a lock (`flock`), and if it is taken, wait for it and look again: often the other run already fixed it. Processes the script starts must not inherit the lock's file descriptor (`9>&-` when the lock is on fd 9), or the lock stays held as long as the app runs.
- **A busy worker is not a frozen one.** A single-threaded worker in the middle of a long request doesn't answer an `http` check either. Before killing a worker for not answering, require it to stay unresponsive for several minutes while using no CPU, and avoid doing it during hours when long jobs run.
- **Keep it under `scripttimeout`**, and add a `--dry-run` mode that prints what it would do, so it can be tested on a live server.

### Cross compile

Build a static Linux binary for the server's CPU (`uname -m`: `x86_64` = amd64, `aarch64` = arm64):

```
$ GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o gocontrol.linux-amd64 .
$ GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o gocontrol.linux-arm64 .
```

On the server, test the new binary next to the running one with `-once` before switching.
