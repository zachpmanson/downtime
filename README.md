# Downtime

HTTP and TCP uptime monitor with a status page, SQLite history, and optional XMPP alerts.

```sh
umask 077
cp config.example.json config.json # edit the monitors
nix run . -- -config config.json    # or: go run . -config config.json
```

Open <http://localhost:8080>. JSON is at `/api/status` or `/api/status/<page>`.
For NixOS, import `nixosModules.default` and set `services.downtime` (see [module.nix](module.nix)).

Set `count_unmonitored_as_down: true` on a monitor to count missed checks as failures in its uptime percentage only. By default only recorded checks count. Missing checks are estimated from the time between probes rounded to the nearest configured interval (including historical gaps, using today’s interval). No checks are invented before the first sample. Daily bars and alerts always use observations.

With XMPP enabled, Downtime sends one message when monitoring resumes after a gap longer than five minutes or twice the fastest alerting monitor’s interval, whichever is greater. It reports time between checks, not confirmed downtime. Keep the state file across restarts.

Keep the database and backups private: failed HTTP checks can store unredacted response headers.
