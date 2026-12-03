# N-Ops-PLD-Cron

**Repository:** [github.com/Neko-Nik-Org/N-Ops-PLD-Cron](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron)

A scheduled downloader, written in Go and run in Docker. It downloads the [Have I Been Pwned](https://haveibeenpwned.com/Passwords) **Pwned Passwords**
dataset, stores it in the compact **sha1t48** binary format, and keeps it up to date on a schedule.
Each update replaces the old dataset in a single step, so readers never see a mix of old and new files.
Your API checks passwords by reading files from a folder; it never calls HIBP at request time.

- **Format:** one file per 5-hex SHA-1 prefix (`00000.bin` … `FFFFF.bin`), 6 bytes per hash,
  sorted, ~13 GB total. Byte-compatible with the Rust crate `hibp-bin-fetch`.
- **Scheduler:** e.g. every 5 days at 03:00, running inside Docker (no cron or systemd).
- **Safe replacement:** the new dataset is built in staging, checked, and then swapped in by switching a symlink.
- **Incremental:** unchanged prefixes return `304 Not Modified` and are hard-linked from the previous
  release instead of downloaded again.
- **Resumable:** after a crash, stop or reboot, the next run continues where it stopped.
- **Health check:** built in; Docker shows `(healthy)` / `(unhealthy)`.
- **Dependencies:** Go standard library only.

---

## Contents
1. [Requirements](#1-requirements)
2. [Project structure](#2-project-structure)
3. [Quick start with Docker](#3-quick-start-with-docker)
4. [Configuration](#4-configuration)
5. [Running without Docker](#5-running-without-docker)
6. [Using the dataset from your API](#6-using-the-dataset-from-your-api)
7. [How it works](#7-how-it-works)
8. [Operations](#8-operations)
9. [Troubleshooting](#9-troubleshooting)
10. [Flag reference](#10-flag-reference)
11. [Credits and license](#11-credits-and-license)

---

## 1. Requirements

| | |
|---|---|
| Docker | Docker Engine 20.10+ with the Compose plugin (`docker compose`) |
| Go (only for running without Docker) | 1.25+ |
| Disk | **~13 GB** per dataset; budget **~26 GB** (new + previous release during an update) |
| Inodes | ~1.05 million files per release; check with `df -i` |
| Network | Outbound HTTPS to `api.pwnedpasswords.com`. A full first download is ~45 GB of gzip traffic and takes ~40–60 min |

---

## 2. Project structure

```
N-Ops-PLD-Cron/
├── cmd/
│   └── hibp-fetch/        downloader + scheduler + healthcheck (the only binary)
├── internal/
│   ├── sha1t48/           sha1t48 format: parse, sort, validate
│   ├── fetch/             HTTP client: gzip, retries, ETag / 304
│   └── store/             staging, safe writes, validation, symlink swap, cleanup
├── Dockerfile
├── docker-compose.yml
├── .dockerignore
├── .gitignore
├── go.mod
└── README.md
```

---

## 3. Quick start with Docker

All commands are run from the repository folder. Use `sudo` if your user isn't in the `docker` group.

### Step 0: Get the code

```sh
git clone https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron.git
cd N-Ops-PLD-Cron
```

To update an existing checkout later:

```sh
cd N-Ops-PLD-Cron
git pull
docker compose up -d --build       # rebuild and restart with the new code
```

### Step 1: Choose the data folder

In `docker-compose.yml`, the host folder mounted at `/data` holds the dataset:

```yaml
    volumes:
      - ./data-dryrun:/data          # host folder : container folder
```

For production, use a folder with a clear name and enough space, e.g. `- /srv/hibp:/data`.
The container runs as **root**, so the files it creates on the host are owned by root.

### Step 2: Test with a dry run (~100 MB, recommended first)

Edit `docker-compose.yml` and enable dry-run mode:

```yaml
    environment:
      HIBP_EVERY: "10m"              # repeat every 10 minutes so you can watch files get replaced
      HIBP_AT: ""
      HIBP_DRY_RUN: "true"
      HIBP_MAX_DOWNLOAD_MB: "100"
```

```sh
docker compose up -d --build
docker compose logs -f hibp-fetch
```

You should see `scheduler started` → `starting` → `activated new release` → `done ...` →
`next run scheduled`. Ten minutes later the next run shows `reused_304=...`, which means
unchanged files were reused rather than downloaded again.

Check it on the host:

```sh
ls -l ./data-dryrun/                          # current -> releases/<time>-dryrun
cat ./data-dryrun/current/manifest.json       # "partial": true, prefixes, records, downloaded_bytes
ls ./data-dryrun/current | head               # 00000.bin 00001.bin ...
```

A dry run downloads prefixes from `00000` onwards, so it only covers a small part of the hash space.

### Step 3: Switch to production

Put the production settings back in `docker-compose.yml`:

```yaml
    environment:
      HIBP_EVERY: "5d"
      HIBP_AT: "03:00"
      TZ: "Asia/Kolkata"
      HIBP_WORKERS: "64"
      HIBP_KEEP: "2"
      # HIBP_DRY_RUN: "true"
      # HIBP_MAX_DOWNLOAD_MB: "100"
```

```sh
docker compose up -d --build
docker compose logs -f hibp-fetch
```

If there's no full dataset yet, the **first full download starts immediately** (~40–60 min).
Progress is logged every 10 seconds:

```
level=INFO msg=progress done=52311 total=1048576 pct=5.0 wire_mb=2245.1 prefix_per_s=448 eta_if_all=37m2s
```

A dry-run dataset in the same folder doesn't count as a full one. Once the full dataset is ready,
`current` switches to it. The newest dry-run release is kept under `releases/…-dryrun`, and you can delete it with
`sudo rm -rf <data folder>/releases/*-dryrun`.

### Step 4: Verify

```sh
docker compose ps                                                     # STATUS: Up ... (healthy)
docker compose exec hibp-fetch hibp-fetch -healthcheck                # healthy: pid=1 heartbeat=... dataset age=...
cat ./data-dryrun/current/manifest.json                               # on the host: "partial": false, prefixes=1048576, records≈2 billion
```

After that it refreshes on its own schedule (every 5 days at 03:00 with the settings above).

### Without Compose (plain `docker run`)

```sh
docker build -t neko7nik/n-ops-pld-cron .
docker run -d --name hibp-fetch --restart unless-stopped \
  -e HIBP_EVERY=5d -e HIBP_AT=03:00 -e TZ=Asia/Kolkata \
  -v /srv/hibp:/data \
  neko7nik/n-ops-pld-cron
docker logs -f hibp-fetch
```

---

## 4. Configuration

Set these as environment variables in `docker-compose.yml`. Each one also has a command-line flag (see [Flag reference](#10-flag-reference)).

| Variable | Default (Docker) | Meaning |
|---|---|---|
| `HIBP_EVERY` | `5d` | Refresh interval. Units `m`, `h`, `d`, `w`, combinable: `5d`, `1w`, `12h`, `1d12h` |
| `HIBP_AT` | `03:00` | Time(s) of day, 24h, comma-separated: `03:00` or `03:00,15:30` |
| `TZ` | `UTC` | Timezone for `HIBP_AT`, e.g. `Asia/Kolkata` |
| `HIBP_DATA_DIR` | `/data` | Dataset folder inside the container |
| `HIBP_WORKERS` | `64` | Parallel downloads |
| `HIBP_KEEP` | `2` | Full releases to keep (current + one for rollback) |
| `HIBP_DRY_RUN` | – | `true` = download only a subset (testing) |
| `HIBP_MAX_DOWNLOAD_MB` | `100` (dry run) | Dry run: stop after this many MB received |
| `HIBP_HEALTH_STALE_AFTER` | 2 × `HIBP_EVERY` | Health check reports unhealthy if the dataset is older than this |

### Schedule examples

| `HIBP_EVERY` | `HIBP_AT` | Runs |
|---|---|---|
| `5d` | `03:00` | **every 5 days at 03:00** (default) |
| `5d` | *(empty)* | 5 days after the previous run started, at whatever time that was |
| *(empty)* | `03:00` | every day at 03:00 |
| *(empty)* | `03:00,15:30` | twice a day |
| `1w` | `02:30` | weekly at 02:30 |

Scheduling rules:
- **No dataset yet → it runs immediately**, whatever the schedule.
- The schedule is calculated from `current/manifest.json` in the data folder, so restarting,
  redeploying or rebuilding the container **doesn't reset the 5-day count**.
- A failed run is retried after 1 hour (`-retry-interval`).
- With `HIBP_EVERY` + `HIBP_AT`, there's a 1-hour grace period, so a run that started at 03:20 still
  gives "5 days later at 03:00" instead of slipping a day.

---

## 5. Running without Docker

```sh
git clone https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron.git
cd N-Ops-PLD-Cron
go build -o bin/ ./cmd/...        # -> bin/hibp-fetch
go test ./...
```

**Dry run (~100 MB):**

```sh
./bin/hibp-fetch -data-dir ./data-dryrun -dry-run                    # 100 MB from prefix 00000
./bin/hibp-fetch -data-dir ./data-dryrun -dry-run -from 5B700        # range that contains "password"
./bin/hibp-fetch -data-dir ./data-dryrun -dry-run -max-download-mb 500
./bin/hibp-fetch -data-dir ./data-dryrun -dry-run -limit 1000        # exactly 1000 prefixes
cat ./data-dryrun/current/manifest.json                              # what was downloaded
```

**Full run once (one-shot mode):** with no `-every`/`-at`, it runs once and exits. It does nothing
if the dataset is younger than `-min-age` (5 days); `-force` runs it anyway.

```sh
./bin/hibp-fetch -data-dir /srv/hibp
```

**Scheduler mode (same as Docker):**

```sh
./bin/hibp-fetch -data-dir /srv/hibp -every 5d -at 03:00
```

Press `Ctrl+C` to stop. Running it again continues where it stopped.

---

## 6. Using the dataset from your API

### Rule: always read `<data folder>/current`

`current` is a symlink that gets switched to each new release. Always read files through it,
and never through a `releases/...` folder.

### How your hasher looks up a hash

1. SHA-1 the password, as 40 uppercase hex characters, e.g. `5BAA61E4C9B93F3F0682250B6CF8331B7EE68FD8`.
2. File = `<data folder>/current/` + first 5 hex chars + `.bin` → `current/5BAA6.bin`.
3. Key = hex characters **4–15** decoded to 6 bytes (= raw SHA-1 bytes `[2:8]`) → `61 E4 C9 B9 3F 3F`.
4. Read the file (~12 KB) and **binary-search** it as an array of 6-byte records (record `i` is at
   byte offset `i*6`, sorted ascending, compared byte-by-byte). Found → the password is pwned.

```go
sum := sha1.Sum([]byte(password))
prefix := strings.ToUpper(hex.EncodeToString(sum[:]))[:5]
data, err := os.ReadFile(filepath.Join(hibpDir, prefix+".bin")) // hibpDir = ".../current"
key := sum[2:8]
n := len(data) / 6
i := sort.Search(n, func(i int) bool { return bytes.Compare(data[i*6:i*6+6], key) >= 0 })
pwned := err == nil && i < n && bytes.Equal(data[i*6:i*6+6], key)
```

- Open the file **on every lookup** (don't cache file handles or paths resolved at startup), so a new
  release is picked up automatically, with no restart.
- A missing prefix file means the dataset is incomplete (dry run, or the first download is still running).
  Treat it as *unknown*, not *safe*.
- Matching uses the first 64 bits of the SHA-1 (5-hex prefix + 48-bit record), as the format defines.

### API in Docker

Mount the **whole data folder read-only**, and read `<mount>/current` inside it:

```yaml
services:
  api:
    image: your-api:latest
    environment:
      HIBP_DIR: /hibp/current
    volumes:
      - ./data-dryrun:/hibp:ro       # same host folder as hibp-fetch
```

Don't mount `current` itself (e.g. `./data-dryrun/current:/hibp`). Docker resolves a mounted symlink
once, so the API would keep reading the old release forever. The symlink is relative, so any mount path works.

### API on the host (no Docker)

Use `<host folder>/current`, e.g. `/srv/hibp/current`. The files are world-readable.

---

## 7. How it works

### Data source
`GET https://api.pwnedpasswords.com/range/{00000…FFFFF}` (1,048,576 requests, gzip). Each response
has lines of the form `SUFFIX(35 hex):COUNT`.

### sha1t48 format
- File `{PREFIX}.bin` holds every hash whose SHA-1 starts with those 5 hex characters.
- Each record is **6 bytes** = SHA-1 hex characters 4–15 (raw SHA-1 bytes `[2:8]`). There's no header and no counts.
- Records are sorted ascending with no duplicates, so the lookup is a binary search over `size / 6` records.

### Folder layout

```
<data folder>/
├── current -> releases/2026-12-01T03-00-00Z   ← readers use THIS
├── releases/
│   ├── 2026-11-26T03-00-00Z/                  ← previous (rollback)
│   └── 2026-12-01T03-00-00Z/                  ← 00000.bin … FFFFF.bin, manifest.json, etags.tsv
├── staging/                                   ← build in progress (resumable)
├── .heartbeat                                 ← updated every minute by the scheduler
└── hibp.lock                                  ← prevents two runs at once
```

### How a new dataset replaces the old one
1. **Build in staging.** Each prefix is written to a temp file and renamed to `X.bin`, so no file is ever left half-written.
2. **Reuse unchanged files.** The previous ETag is sent as `If-None-Match`; on `304 Not Modified` the old file
   is **hard-linked** (no download, no extra disk space).
3. **Check.** All 1,048,576 files are present, every size is a non-zero multiple of 6, and the record count is ≥ 95%
   of the previous release (`-min-ratio`).
4. **Flush** to disk, then rename `staging/` → `releases/<timestamp>/`.
5. **Swap.** A new symlink `current.tmp` is created and renamed over `current` in a single operation.
   Readers see the old dataset or the new one, never a mix.
6. **Clean up.** Old releases beyond `HIBP_KEEP` are deleted. The one `current` points to is never deleted,
   and requests that still have an old file open finish normally.

If any step fails, `current` isn't changed and your API keeps serving the last good dataset.

### Dry-run safety
Dry-run releases are marked `"partial": true` and named `…-dryrun`. **A dry run never replaces a full dataset.**
If `current` is already full, the dry run is built but not switched in.

---

## 8. Operations

All commands use Compose from the `N-Ops-PLD-Cron` folder.

| Task | Command |
|---|---|
| Follow logs | `docker compose logs -f hibp-fetch` |
| Status / health | `docker compose ps` |
| Health details | `docker compose exec hibp-fetch hibp-fetch -healthcheck` |
| Health history | `docker inspect --format '{{json .State.Health}}' $(docker compose ps -q hibp-fetch)` |
| Dataset info | `cat <data folder>/current/manifest.json` |
| Stop (resumes on next start) | `docker compose stop` |
| Start | `docker compose start` |
| Update to the latest code | `git pull && docker compose up -d --build` |

### Refresh now (without waiting for the schedule)

```sh
docker compose exec -e HIBP_EVERY= -e HIBP_AT= hibp-fetch hibp-fetch -force
```

This runs once inside the running container, and the scheduler then times its next run from this refresh.
(`HIBP_EVERY=`/`HIBP_AT=` are cleared so this command runs once and exits, rather than starting a second scheduler.)

### Health check

The image runs `hibp-fetch -healthcheck` every minute. It's built into the binary because the
image has no shell. It reports **unhealthy** when any of these fail:

1. **Process.** The scheduler process isn't running. The check matches the full command line in
   `/proc/*/cmdline`, like `pgrep -f`; plain `pgrep` would miss names longer than 15 characters.
2. **Heartbeat.** `/data/.heartbeat` is older than 5 minutes, which means the loop is hung.
3. **Freshness.** The dataset is older than `HIBP_HEALTH_STALE_AFTER` (default 2 × `HIBP_EVERY` = 10 days),
   which means refreshes keep failing.

While the first download is running there's no dataset yet, and that counts as healthy.

### Rollback to the previous release

Run on the host, in the data folder (the container has no shell):

```sh
cd /srv/hibp                       # your data folder
ls releases/                       # pick the older one
sudo ln -sfn releases/2026-11-26T03-00-00Z current.tmp && sudo mv -T current.tmp current
```

Your API switches over immediately. Because the schedule follows `current`, an older dataset may bring
the next refresh forward.

### Delete everything / start over

```sh
docker compose down
sudo rm -rf ./data-dryrun          # files are owned by root
```

---

## 9. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `unhealthy: no heartbeat file` | Scheduler can't write to `/data`. Check `docker compose logs hibp-fetch`; it names the folder and the fix. Make sure the host folder exists and is mounted. |
| Container restarts repeatedly | It stops at startup when `/data` isn't writable or a setting is invalid (e.g. `HIBP_EVERY=5x`). Read the last log line. |
| `unhealthy: dataset is ... old` | Refreshes keep failing (network, disk full). Check the logs for `scheduled run failed`. |
| `UNKNOWN (prefix not in this dataset)` | Dataset is a dry run or the first download is still running. |
| `dataset is fresh; nothing to do` | One-shot mode and the data is younger than 5 days. Add `-force`. |
| `dry run: current points at a full dataset; NOT swapping` | Expected: dry runs never replace real data. Use a separate folder for tests. |
| `validation: record count ... below 95%` | HIBP returned much less data than last time, so the release wasn't switched in (safety check). Retried automatically. |
| `another hibp-fetch run holds the lock` | A run is already in progress. Wait, or check for a second container using the same folder. |
| Can't delete files on the host | Created by root in the container. Use `sudo`. |
| `no space left on device` | Free space or move the data folder. Needs ~26 GB in the worst case, plus ~1M free inodes (`df -i`). |

---

## 10. Flag reference

`hibp-fetch -h`

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-every` | `HIBP_EVERY` | – | Scheduler interval (`5d`, `1w`, `12h`) |
| `-at` | `HIBP_AT` | – | Scheduler time(s) of day (`03:00,15:30`, uses `TZ`) |
| `-retry-interval` | | `1h` | Scheduler: wait after a failed run |
| `-data-dir` | `HIBP_DATA_DIR` | `/var/lib/hibp` (`/data` in Docker) | Dataset folder |
| `-workers` | `HIBP_WORKERS` | `64` | Parallel downloads |
| `-keep` | `HIBP_KEEP` | `2` | Full releases to keep |
| `-min-age` | | `120h` | One-shot: skip if dataset is younger |
| `-force` | | `false` | One-shot: ignore `-min-age` |
| `-dry-run` | `HIBP_DRY_RUN=true` | `false` | Download a subset; release marked partial |
| `-max-download-mb` | `HIBP_MAX_DOWNLOAD_MB` | `100` (dry run) | Dry run: stop after this many MB received |
| `-from` | | `00000` | Dry run: first prefix |
| `-limit` | | `0` | Dry run: number of prefixes (0 = until MB limit) |
| `-timeout` | | `60s` | Per-request timeout |
| `-retries` | | `10` | Retries per prefix (exponential backoff + jitter, honours `Retry-After`) |
| `-min-ratio` | | `0.95` | Don't switch in a release that shrank below this ratio |
| `-staging-ttl` | | `24h` | Resume an interrupted build only if it is younger than this |
| `-user-agent` | | `hibp-fetch-go/1.0` | HTTP User-Agent |
| `-progress` | | `10s` | Progress log interval |
| `-healthcheck` | | | Run the health check and exit (0 healthy, 1 unhealthy) |
| `-health-stale-after` | `HIBP_HEALTH_STALE_AFTER` | 2 × every | Health: max dataset age |


---

## 11. Credits and license

- Password data: **[Have I Been Pwned](https://haveibeenpwned.com/Passwords)** Pwned Passwords by Troy Hunt,
  licensed **CC BY 4.0**. This repository and its Docker image contain no data; each installation
  downloads its own copy. If you redistribute the downloaded data, credit Have I Been Pwned.
- The sha1t48 file format comes from the Rust crate
  [`hibp-bin-fetch`](https://crates.io/crates/hibp-bin-fetch) (MIT). This is an independent Go implementation.

Issues and contributions: [github.com/Neko-Nik-Org/N-Ops-PLD-Cron/issues](https://github.com/Neko-Nik-Org/N-Ops-PLD-Cron/issues)
