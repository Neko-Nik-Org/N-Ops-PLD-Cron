<!--
  Docker Hub repository overview for hibp-fetch (N-Ops-PLD-Cron).
  Meant to be pushed to Docker Hub by a GitHub Action (e.g. peter-evans/dockerhub-description).
  Docker Hub limit: 25,000 characters. Relative links do not work on Docker Hub, so use absolute URLs.

  PLACEHOLDERS to replace before / when wiring up the action:
    {{DOCKERHUB_IMAGE}}   e.g. nekoniknorg/hibp-fetch
    {{LATEST_VERSION}}    e.g. 1.0.0
-->

# hibp-fetch

**Source:** [github.com/Neko-Nik-Org/N-Ops-PLD-Cron](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron)

A scheduled downloader for the [Have I Been Pwned](https://haveibeenpwned.com/Passwords) **Pwned Passwords**
dataset. It stores the data in the compact **sha1t48** binary format and keeps it up to date on a schedule,
so your API can check passwords by reading local files and never calls HIBP at request time.

- **Format:** one file per 5-hex SHA-1 prefix (`00000.bin` … `FFFFF.bin`), 6 bytes per hash, sorted, ~13 GB total.
  Byte-compatible with the Rust crate `hibp-bin-fetch`.
- **Built-in scheduler:** e.g. every 5 days at 03:00. No cron or systemd needed.
- **Safe replacement:** each new dataset is built in staging, checked, then swapped in with a single symlink switch.
  Readers never see a mix of old and new files.
- **Incremental:** unchanged prefixes (`304 Not Modified`) are hard-linked from the previous release.
- **Resumable:** after a crash, stop or reboot, the next run continues where it stopped.
- **Health check:** built in; Docker shows `(healthy)` / `(unhealthy)`.
- **Small image:** static Go binary on `distroless/static`, no shell.

---

## Supported tags

<!-- TODO: update when the release workflow and tagging scheme are final -->

| Tag | Description |
|---|---|
| `latest` | Latest build from `main` |
| `{{LATEST_VERSION}}` | Release version |
| `<major>.<minor>` | Latest patch of a minor release |

**Architectures:** <!-- TODO: e.g. linux/amd64, linux/arm64 --> `linux/amd64`

---

## Quick start

```sh
docker run -d --name hibp-fetch --restart unless-stopped \
  -e HIBP_EVERY=5d -e HIBP_AT=03:00 -e TZ=Asia/Kolkata \
  -v /srv/hibp:/data \
  {{DOCKERHUB_IMAGE}}:latest

docker logs -f hibp-fetch
```

If there's no dataset yet, the first full download starts immediately (~45 GB of gzip traffic, ~40–60 min).
After that it refreshes on its schedule.

### Docker Compose

```yaml
services:
  hibp-fetch:
    image: {{DOCKERHUB_IMAGE}}:latest
    restart: unless-stopped
    environment:
      HIBP_EVERY: "5d"
      HIBP_AT: "03:00"
      TZ: "Asia/Kolkata"
      HIBP_WORKERS: "64"
      HIBP_KEEP: "2"
    volumes:
      - /srv/hibp:/data
    stop_grace_period: 1m
```

### Try it first with a dry run (~100 MB)

```sh
docker run --rm \
  -e HIBP_EVERY= -e HIBP_AT= \
  -e HIBP_DRY_RUN=true -e HIBP_MAX_DOWNLOAD_MB=100 \
  -v "$PWD/data-dryrun:/data" \
  {{DOCKERHUB_IMAGE}}:latest
```

Dry-run releases are marked partial and **never replace a full dataset**.

---

## Requirements

| | |
|---|---|
| Disk | ~13 GB per dataset; budget **~26 GB** (new + previous release during an update) |
| Inodes | ~1.05 million files per release (`df -i`) |
| Network | Outbound HTTPS to `api.pwnedpasswords.com` |

The container runs as **root**, so files it creates on the host are owned by root.

---

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `HIBP_EVERY` | `5d` | Refresh interval. Units `m`, `h`, `d`, `w`, combinable: `5d`, `1w`, `12h`, `1d12h` |
| `HIBP_AT` | `03:00` | Time(s) of day, 24h, comma-separated: `03:00` or `03:00,15:30` |
| `TZ` | `UTC` | Timezone for `HIBP_AT`, e.g. `Asia/Kolkata` |
| `HIBP_DATA_DIR` | `/data` | Dataset folder inside the container |
| `HIBP_WORKERS` | `64` | Parallel downloads |
| `HIBP_KEEP` | `2` | Full releases to keep (current + one for rollback) |
| `HIBP_DRY_RUN` | – | `true` = download only a subset (testing) |
| `HIBP_MAX_DOWNLOAD_MB` | `100` (dry run) | Dry run: stop after this many MB received |
| `HIBP_HEALTH_STALE_AFTER` | 2 × `HIBP_EVERY` | Unhealthy if the dataset is older than this |

The schedule is calculated from the dataset on disk, so restarting or upgrading the container
doesn't reset the countdown. A failed run is retried after 1 hour.

All flags: `docker run --rm {{DOCKERHUB_IMAGE}}:latest -h`

---

## Volume layout

```
/data/
├── current -> releases/<timestamp>   ← readers use THIS
├── releases/                         ← current + previous (rollback)
├── staging/                          ← build in progress (resumable)
├── .heartbeat
└── hibp.lock
```

---

## Using the dataset from your API

Mount the **whole data folder read-only** and read `<mount>/current`:

```yaml
  api:
    image: your-api:latest
    environment:
      HIBP_DIR: /hibp/current
    volumes:
      - /srv/hibp:/hibp:ro
```

Don't mount `current` itself: Docker resolves a mounted symlink once, so the API would keep reading the old release.

Lookup: SHA-1 the password (uppercase hex), open `current/<first 5 hex>.bin`, and binary-search it as an
array of 6-byte records for SHA-1 bytes `[2:8]`. Open the file on every lookup so new releases are picked up
without a restart. A missing prefix file means the dataset is incomplete: treat it as *unknown*, not *safe*.

Full details and a Go example: [README → Using the dataset from your API](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron#6-using-the-dataset-from-your-api)

---

## Operations

| Task | Command |
|---|---|
| Health details | `docker exec hibp-fetch hibp-fetch -healthcheck` |
| Refresh now | `docker exec -e HIBP_EVERY= -e HIBP_AT= hibp-fetch hibp-fetch -force` |
| Dataset info | `cat /srv/hibp/current/manifest.json` (on the host) |
| Upgrade | `docker pull {{DOCKERHUB_IMAGE}}:latest` and recreate the container |

The health check reports **unhealthy** if the scheduler process is gone, the heartbeat is older than
5 minutes, or the dataset is older than `HIBP_HEALTH_STALE_AFTER`.

More: [Operations](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron#8-operations) ·
[Troubleshooting](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron#9-troubleshooting) ·
[Flag reference](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron#10-flag-reference)

---

## Credits and license

- Password data: **[Have I Been Pwned](https://haveibeenpwned.com/Passwords)** Pwned Passwords by Troy Hunt,
  licensed **CC BY 4.0**. This image contains no data; each installation downloads its own copy.
  If you redistribute the downloaded data, credit Have I Been Pwned.
- sha1t48 format from the Rust crate [`hibp-bin-fetch`](https://crates.io/crates/hibp-bin-fetch) (MIT).
  This is an independent Go implementation.
- This project: [GPL-3.0](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron/blob/main/LICENSE)

Issues: [github.com/Neko-Nik-Org/N-Ops-PLD-Cron/issues](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron/issues)
