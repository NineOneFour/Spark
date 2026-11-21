# Installing Spark

Spark has three pieces:

- **The skill** builds a snapshot of the project when you say `Spark, go` and sends it to Spark. A second skill, Spark Handoff, writes `handoff.md` when you say `Spark, handoff`.
- **Autospark** (`autospark.py`) runs the skill each night in every project with commits newer than its snapshot.
- **The helper** (`spark_client.py`) is how the skills and autospark talk to Spark: it sends snapshots, reads them back and lists the project types. It needs only `python3`.
- **The web app** stores everything in one SQLite file, shows the snapshots as cards, and has a settings page.

Everything ships in one Docker image. The container owns one host folder, **SparkRoot** (for example `~/Documents/Spark`), and fills it on start:

```text
SparkRoot/
  spark.db          everything Spark stores: snapshots, settings, each project's priority and archive flag, accounts
  connection.json   local only: the URL and key the skills use to reach Spark (mode 0600)
  spark_client.py   the helper the skills and autospark use
  autospark.py      runs the skill where a snapshot is stale; run on the host by cron
  setup.sh          setup and upgrade (a copy; the repo has the same script)
  INSTALL.md        this file
  Skill/            the Spark skill
  HandoffSkill/     the Spark Handoff skill
```

## 1. Set up

Needs Docker and `python3`. From a checkout of this repo:

```sh
./setup.sh
```

`setup.sh` does the whole setup:

1. Creates SparkRoot, `~/Documents/Spark`. If Docker created it, root would own it and the container couldn't write to it.
2. Pulls the image, [`nineonefour/spark`](https://hub.docker.com/r/nineonefour/spark), and starts the `spark` container on `127.0.0.1:9140`, running as you so every file in SparkRoot stays yours, and waits until the dashboard answers.
3. Links `~/.claude/skills/spark` to `SparkRoot/Skill` and `~/.claude/skills/spark-handoff` to `SparkRoot/HandoffSkill`.
4. Asks which folder holds your projects (default `~/Projects`, if you have one) and adds it to Spark as a scan root, through `spark_client.py`. It asks only on a terminal and only while no scan root is set, so a rerun doesn't ask again.
5. Removes the cron line of the old collector, if there is one (see [Upgrading](#upgrading-from-01x)).
6. If Claude Code (`claude`) is installed, adds a cron line that runs autospark nightly at 03:00, logged to `SparkRoot/autospark.log`. See [Autospark](#autospark).

A new install has no cards until a snapshot arrives: say `Spark, go` in a project, or run autospark.

Options:

- **`--root DIR`:** another SparkRoot.
- **`--port PORT`:** another port.
- **`--image IMAGE`:** another image, such as a pinned version (`nineonefour/spark:0.1.0`) or one you built from the repo (`docker build -t spark .`, then `--image spark`). A name without a `/` is never pulled.
- **Login:** set `SPARK_USERNAME` and `SPARK_PASSWORD` (at least 15 characters) when you run it: `SPARK_USERNAME=me SPARK_PASSWORD=... ./setup.sh`.

The dashboard is at http://localhost:9140.

`setup.sh` also passes the container `-e SPARK_LOCAL_URL=http://localhost:<port>`, the URL the host's skills reach Spark at (see the settings table below).

**By hand instead.** Other settings, such as `SPARK_ALLOW_NETWORK`, need the container started yourself. Then run `setup.sh`: it keeps them, and does the links, scan root and cron. If you publish a port other than 9140, add `-e SPARK_LOCAL_URL=http://localhost:<port>`:

```sh
mkdir -p ~/Documents/Spark
docker run -d --name spark \
  -p 127.0.0.1:9140:9140 \
  --user "$(id -u):$(id -g)" \
  -v ~/Documents/Spark:/spark \
  --restart unless-stopped \
  nineonefour/spark
```

- **`-p`:** keep `127.0.0.1:` unless login is on. Without login, anyone who can reach the page can change the settings.
- **Other machines:** a local answers only at `localhost` (or `127.0.0.1`). To open it by another name or address, set `-e SPARK_ALLOW_NETWORK=true`, and turn login on.
- **Compose:** copy [`docker-compose.example.yml`](docker-compose.example.yml) to `docker-compose.yml`, set the path and `user:` (and `SPARK_LOCAL_URL`, if you publish another port), and run `docker compose up -d`. Then run `~/Documents/Spark/setup.sh --host-only` for the links, scan root and cron. Without `--host-only` it would start a second container, since Compose names the container differently.

## 2. Add scan roots

`setup.sh` adds the first one. To add more, or if you skipped it, open **Settings** on the dashboard and add the folders to scan, such as `~/Projects`. Each path must start with `/` or `~/`, and `~` means your home folder on the host. Only autospark uses scan roots, and it picks them up on its next run; the skill doesn't need them.

## 3. Use it

In any project, tell your coding agent `Spark, go`. The skill builds the snapshot and sends it to Spark with the project's folder path, through `spark_client.py`, and the card appears. It writes no `spark.md` in the project. If Spark isn't running or the snapshot is rejected, the skill says why, prints the snapshot in the chat and gives the command to send it again.

A new card starts at priority 3 (When I can). Change its priority, or archive the project, on its page. Archived projects are hidden; unarchive them under **Settings → Archived**. Each project page also has **Download spark.md**, which saves the stored snapshot exactly as it was sent (on a team server, the tab you are viewing).

To pass a project to someone else, tell your coding agent `Spark, handoff`. It writes `handoff.md` in the project root: everything a new owner needs to take the project over. It asks first whether the previous owner is there to answer questions; if not, it drafts from the repo and marks what it could not confirm. If Spark has a snapshot for the project, it reads it through `spark_client.py` as one more source. The file stays in the repo; the dashboard doesn't show it.

## Autospark

Each night `autospark.py` asks Spark for the scan roots and for the folders it already has a snapshot for, then checks every one of those folders, and every git repo under the scan roots unless **Settings → Scan roots** has the checkbox for every git repo cleared. A project is stale when its newest commit is newer than its stored snapshot's `last_updated`, or Spark has no snapshot for it yet. Commits that change only `spark.md` don't count.

In each stale project it runs `claude -p "Spark, go"`. Nobody is there to answer, so where the skill would ask, it guesses, such as the closest project type. Claude may read anything but runs only read-only commands plus the two `spark_client.py` commands (list the types, send the snapshot), and writes no files. A repo that already has a linked snapshot at or below its top doesn't get a new one at its top. Each run uses your Claude Code account.

If Spark is down, or a snapshot is rejected, autospark logs it in `autospark.log` and the project stays stale until the next night.

**Adoption.** A folder under the scan roots that still holds a `spark.md` from before the upgrade, and that Spark has no link for, has that file sent once, as it is, without running Claude. Spark keeps whichever snapshot is newer, the one it already has or the one sent. That is how the projects you had before the upgrade get their folder paths. The old `spark.md` files stay in your project folders and are otherwise ignored; delete them by hand if you like.

To run it now:

```sh
python3 ~/Documents/Spark/autospark.py
```

To turn it off, delete its line with `crontab -e`; rerunning `setup.sh` adds it back. To stop it from creating first snapshots in git repos, clear the every-git-repo checkbox under **Settings → Scan roots**.

## Sharing with a team

A team runs one Spark in **remote** mode on a server, and each person's own Spark (**local** mode, the default) pushes to it. Each push is tagged with the person's username, so a shared project shows one card with a tab per person.

On the server:

```sh
docker run -d --name spark-remote \
  -p 127.0.0.1:9140:9140 \
  --user "$(id -u):$(id -g)" \
  -v /srv/spark:/spark \
  -e SPARK_MODE=remote -e SPARK_USERNAME=admin -e SPARK_PASSWORD=... \
  -e SPARK_URL=https://spark.example.com \
  -e SPARK_TRUSTED_PROXIES=172.17.0.1 \
  --restart unless-stopped \
  nineonefour/spark
```

Put it behind HTTPS (for example Caddy). `SPARK_URL` is the address people open; Spark then refuses any other host name and builds invite links from it. `SPARK_TRUSTED_PROXIES` is your proxy's address as Spark sees it (`172.17.0.1` for a proxy on the Docker host); if it's wrong, the log names the address it saw (`security: ignoring proxy headers from ...`). Then:

1. **Admin:** under **Settings**, pick the project types the remote accepts (or accept all), and under **People** create an invite link for each person. Send the link yourself; it works once, for 7 days. **Remove** next to a person ends their login, sessions and API keys. The projects they pushed stay, renamed to `deleted-<name>` (so the username can be invited again and start clean), and are archived 30 days later. Usernames starting with `deleted-` are kept for this.
2. **Each person:** open the link, set a password, then under **Account** create an API key for each machine. A key is shown once. **Account** also changes your password (which logs out your other sessions) and logs you out everywhere.
3. **On each machine:** in the local Spark's **Settings → Remotes**, add the remote's URL and the key, then tick the project types to send there.

From then on, local pushes a project within a minute of its content, priority or archive changing, and fetches priorities set on the remote every 15 minutes (the last change to reach the remote wins). Archiving locally archives on the remote too; archiving on the remote only hides it there. Only the file's owner or the admin can change its priority or archive it on the remote, and only the admin changes types and colors.

If a remote loses its data, **Push everything again** next to it mirrors this machine to it: every project it has ever sent there, plus any new ones, goes again with its content, priority and archive flag, replacing the remote's. A project archived before it was ever pushed stays local.

### On the Internet

A remote that anyone can reach needs a few things Spark can't do for you. Its defaults are already strict (password length, login and API-key penalties, rate and size limits); this list is the rest.

1. **HTTPS in front.** Run a proxy such as Caddy on the server and keep Spark's port on `127.0.0.1` (`-p 127.0.0.1:9140:9140`), so the proxy is the only way in.
2. **`SPARK_URL`** set to the address people open. Spark then refuses other host names, builds invite links from it, marks cookies Secure and sends HSTS.
3. **`SPARK_TRUSTED_PROXIES`** set to the proxy's address as Spark sees it, so penalties count the real client's address, not the proxy's. If unsure, start without it and look for `security: ignoring proxy headers from ...` in the log.
4. **A long admin password** (at least 15 characters; Spark won't start with less).
5. **Read the security log now and then:** `docker logs spark-remote 2>&1 | grep security:`. Unlock people with `web unlock` (see [Locked out](#locked-out)).
6. **Keep the image current:** `docker pull nineonefour/spark`, then remove and rerun the container with the same flags. `setup.sh` sets up a local Spark only, so it doesn't do this for a remote.

Every limit can be loosened with the settings below; Spark logs a warning at start for each one that is.

## Settings

Everything Spark stores is in `SparkRoot/spark.db`, and the settings page edits it. There are no settings files to edit by hand:

| Setting | Where | Holds |
|---|---|---|
| Scan roots | Settings → Scan roots (local) | Folders autospark scans, for example `~/Projects`, plus a checkbox for whether autospark also runs on every git repo under them (default on) or only on folders that already have a snapshot |
| Skill key | Settings → Skill key (local) | **New key** replaces the key in `connection.json` (see [How the skills reach Spark](#how-the-skills-reach-spark)) |
| Project types | Settings → Project types | Allowed project types, each with a card color |
| Priority colors | Settings → Priority colors | Card color for each priority 1–5 |
| Priority and archive | Each project's page; Settings → Archived | Each project's priority and archive flag. A new project starts at priority 3 |
| Remotes | Settings → Remotes (local) | Remotes to push to, with their API keys |
| Accepted types, projects per person | Settings (remote) | Accept every project type, or a list; `max_projects_per_account` (default 50, `0` for no limit) caps each person's projects, archived ones included |
| Accounts | Settings → People, Account (remote) | Login accounts (bcrypt passwords, hashed API keys) and pending invites |
| Sessions, lockouts | (automatic) | Open login sessions (only hashes of their ids), and failed logins per account and wrong API keys per address. A lockout is cleared by a correct password or key, or by `web unlock` (see [Locked out](#locked-out)) |

A fresh `spark.db` starts with the default project types and colors. A snapshot whose `project_type` isn't listed is hidden.

| Container setting | Default | |
|---|---|---|
| `SPARK_MODE` | `local` | `remote` for a team server (see [Sharing with a team](#sharing-with-a-team)) |
| `SPARK_USERNAME`, `SPARK_PASSWORD` | unset | Set both (`-e SPARK_USERNAME=me -e SPARK_PASSWORD=...`) to require login. Leave both unset for no login. Required on remote, where this is the admin; the username uses lowercase letters, digits and hyphens. Spark won't start if the password is shorter than `SPARK_MIN_PASSWORD_LENGTH` |
| `SPARK_MIN_PASSWORD_LENGTH` | `15` | Shortest password allowed, in characters, for `SPARK_PASSWORD` and new passwords. At most 72 bytes either way. Existing shorter passwords keep working until changed |
| `SPARK_PENALTY_START` | `4` | Failed logins per account (and wrong API keys per address) that wait 2 seconds each. The next waits 30 seconds, then 1, 2, 4, 8, 16 and 32 minutes. `0` means 2 seconds every time. An attempt during a wait isn't checked or counted |
| `SPARK_LOCKOUT_AFTER` | start + 7 (`11`) | The failed login that locks the account until `web unlock`. No lock by default when the start is `0`. Example: five tries 2 seconds apart, then locked: `SPARK_PENALTY_START=0`, `SPARK_LOCKOUT_AFTER=5` |
| `SPARK_LOCKOUT` | `on` | `off`: failed logins only wait, never lock |
| `SPARK_API_RATE` | `120` | Valid API calls per minute; over it, "too many requests". On a remote, per person; on a local, for its skill API as a whole. `0` means no limit. Locals pace themselves to the remote's limit |
| `SPARK_MAX_FILE_KB` | `128` | Largest snapshot, in KB: bigger snapshots aren't shown, pushed, or accepted by a local's skill API or a remote |
| `SPARK_ALLOW_HTTP_REMOTES` | `false` | Local: `http://` remotes work only on private addresses (localhost, `10.x`, `172.16–31.x`, `192.168.x`, Tailscale `100.64–127.x`). `true` allows any |
| `SPARK_SESSION_IDLE` | `24h` | A login session ends after this long without use (a Go duration: `30m`, `8h`). Sessions also end 30 days after login |
| `SPARK_ADDR` | `:9140` | Listen address inside the container |
| `SPARK_LOCAL_URL` | `http://localhost:<port of SPARK_ADDR>` | Local only (ignored on a remote). The URL written into `connection.json`, which the host's skills use to reach Spark: the address the host sees, with no path. Inside Docker Spark can't see its published port, so its default is the container's own port; `setup.sh` sets this from the port it publishes. Set it yourself if you publish another port by hand or with Compose |
| `SPARK_URL` | unset | The address people open, like `https://spark.example.com`. Strongly recommended on a remote that faces the Internet. When set, Spark answers only to that host name, and invite links, the cross-site check, the Secure cookie flag and HSTS (for `https`) come from it |
| `SPARK_ALLOW_NETWORK` | `false` | Local only. `true` lets a local answer to any host name, not just `localhost`, `127.0.0.1` and `[::1]`. Turn login on as well |
| `SPARK_TRUSTED_PROXIES` | unset | Addresses or ranges of your HTTPS proxy, separated by commas, like `172.17.0.1` or `172.16.0.0/12`. Spark believes `X-Forwarded-For` and `X-Forwarded-Proto` only from these |
| `SPARK_ROOT` | `/spark` | SparkRoot inside the container |

Spark logs a warning at start for each setting looser than its default, and runs anyway. Security events (logins, lockouts, password changes, keys, invites, removed accounts, wrong API keys, API throttling and blocked addresses) go to the normal log as lines starting `security:`, with the account and the client's address.

### Locked out

Too many failed logins lock an account. Clear it with:

```sh
docker exec spark web unlock <username>
```

Without Docker, run `./web/web unlock <username>` with the same settings as the server. It works on `spark.db` while Spark is running. A correct password also clears the count once any wait is over.

Wrong API keys count per address the same way. A blocked address gets "this address is blocked"; clear it with `web unlock --ip <address>`.

## How the skills reach Spark

A local Spark has a small API that only the host's skills and autospark use, through `spark_client.py`. It takes a key, not a login, so it works with login on or off. On start Spark makes a key (`spk_` and random characters) and writes `SparkRoot/connection.json`:

```json
{"url": "http://localhost:9140", "key": "spk_..."}
```

The file is mode 0600 and owned by the user Spark runs as. The key exists in plain text only there: `spark.db` keeps just its hash, and `spark_client.py` reads the file itself, so the key never appears on a command line or in an agent's transcript. A remote has no `connection.json` and no skill API.

- **Rotate the key:** **Settings → Skill key → New key**. The file is rewritten at once, and the skills read the new key on their next run.
- **Lost the file:** delete it or let it go missing, and Spark makes a new key on its next start. If only `SPARK_LOCAL_URL` changed, Spark rewrites the file with the same key.
- **Wrong keys** wait on the same per-address schedule as a remote's API keys (see `SPARK_PENALTY_START`), and valid calls share `SPARK_API_RATE`. Clear a blocked address with `web unlock --ip <address>`.
- **A container run as root** (no `--user`) makes `connection.json` root-owned with mode 0600, so the skills on the host can't read it. The container warns about running as root, and `spark_client.py` says the file is unreadable by name. Run with `--user "$(id -u):$(id -g)"`.

## Updating

Rerun `setup.sh`. It pulls the latest image:

```sh
git pull
./setup.sh
```

It recreates the container only when the image is newer or an option changed, and takes the folder, port, image and login from the old container, so a plain rerun keeps them. A container on a local build (`--image spark`) stays on it and isn't pulled; pass `--image nineonefour/spark` to move back. Options you added to a hand-made container with `docker run` are kept if they are `-e` settings; anything else (extra mounts, networks) is not. Recreating loses nothing: all of Spark's data is in SparkRoot.

On every start the container overwrites `spark_client.py`, `autospark.py`, `setup.sh`, `INSTALL.md`, `Skill/` and `HandoffSkill/` with the image's copies, so don't edit those; customize through the settings page instead. `spark.db` and `connection.json` are never overwritten.

### Upgrading from 0.1.x

Versions before this one kept snapshots as files in `Projects/` and settings as JSON in `Config/`, and a collector copied `spark.md` files into SparkRoot. Now Spark stores all of it in `spark.db`, and the skill sends snapshots to Spark instead of writing `spark.md`.

On the first start with the new image, Spark imports `Config/` and `Projects/` into `spark.db` once: project types and colors, scan roots, each project's priority and archive state, remotes, accounts, API keys, invites, sessions, lockouts, the autospark setting (`every_git_repo`) and every snapshot, stored byte for byte. Then it renames the folders to `Config.imported/` and `Projects.imported/` (with `-2` on the end if that name is taken, `-3` after that, and so on). **Nothing is deleted.**

- **Entries that can't be imported** (a bad color, a snapshot file whose name doesn't fit, and the like) are skipped and logged as `import: ... dropped ...`; the originals stay in the `.imported` folder. A `Config/` file that isn't JSON of the right shape stops the start with an `import:` error and changes nothing: fix or remove the file and start again.
- **A failed rename** is logged. Spark runs from `spark.db` anyway and tries the rename again at each start.
- **The import runs once.** What guards it is a marker inside `spark.db`, not the existence of the file, so a crash in the middle never imports twice. If you delete `spark.db` later, Spark starts fresh with the defaults, your data stays in the `.imported` folders, and nothing is imported again by itself.
- **Folder links:** imported snapshots don't know their project folders yet. Autospark's adoption (see [Autospark](#autospark)) links them on its next run; a `Spark, go` in a project links it at once.
- **The old cron line:** rerunning `setup.sh` (also `setup.sh --host-only`) removes the collector's line. If you don't rerun it, delete the line that runs `collector.py` with `crontab -e`; left alone it does nothing useful, since the container removes `collector.py` and cron just fails.
- **`collector.py`** in SparkRoot is removed by the container on start. The `collector/` folder in the repo keeps its name, and now holds `spark_client.py` and `autospark.py`.

**Downgrading.** Stop Spark, rename `Config.imported/` back to `Config/` and `Projects.imported/` back to `Projects/` (use the `-2` names if those are the ones you have), run the previous image, and run its `setup.sh` to bring back the collector's cron line. `spark.db` can stay or be removed; the old version ignores it. The old version sees your data as it was at the upgrade: snapshots, priorities and settings changed since then are only in `spark.db`.

## Backup

Stop Spark and copy `SparkRoot/spark.db`. That is all of Spark's data; `connection.json` can be made again. There is no live backup command. To restore, stop Spark, put the file back, and start it.

SparkRoot must not be on a network filesystem such as SMB or NFS: SQLite isn't reliable there. Spark uses SQLite's rollback journal rather than WAL so that it works on Docker bind mounts, including Docker Desktop and FUSE mounts.

## Removing a project

Archive it on its page. Then, under **Settings → Archived**, tick **Delete for good** and press **Delete**. Only an archived project can be deleted, and on a team server only its owner or an admin. Delete removes the snapshot from this Spark, with its priority, push records and folder links; it can't be undone. Nothing else deletes a snapshot automatically.

Renaming a project or changing its type sends a new card and leaves the old one until you archive and delete it. Two folders whose snapshots have the same name and type share one card, and the newest snapshot wins.

Archiving keeps a card hidden when new snapshots arrive. A deleted card can come back: autospark sends the folder again if it still has an old `spark.md` (adoption) or newer commits under a scan root.

## Without Docker

Build the web app (Go 1.27 or newer) and point it at SparkRoot:

```sh
(cd web && go build -o web .)
SPARK_ROOT=~/Documents/Spark ./web/web    # http://127.0.0.1:9140
```

Then copy `collector/spark_client.py`, `collector/autospark.py`, `setup.sh`, `skill/` (as `Skill/`) and `handoff-skill/` (as `HandoffSkill/`) into that SparkRoot yourself, start Spark once so it writes `connection.json`, and run `SparkRoot/setup.sh --host-only` for the links, scan root and cron. Without `SPARK_ROOT`, the web app uses the folder its binary sits in. `web/web.env.example` lists the settings; pass the file with `-config`.
