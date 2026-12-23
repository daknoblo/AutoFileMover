# AutoFileMover

[![CI](https://github.com/daknoblo/AutoFileMover/actions/workflows/ci.yml/badge.svg)](https://github.com/daknoblo/AutoFileMover/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/daknoblo/AutoFileMover)](https://github.com/daknoblo/AutoFileMover/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/daknoblo/AutoFileMover)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![GHCR](https://img.shields.io/badge/ghcr.io-autofilemover-blue?logo=docker)](https://github.com/daknoblo/AutoFileMover/pkgs/container/autofilemover)
[![Docs](https://img.shields.io/badge/docs-github%20pages-4f8cff)](https://daknoblo.github.io/AutoFileMover/)

A self-hosted service that detects downloaded media, classifies it semantically
through an **AI endpoint** and moves it into the matching **Jellyfin library**
(movies, series, documentaries).

Written in **Go**, runs as a **Docker container** and ships a web interface
(intended to run behind a reverse proxy).

📖 **Documentation & demo:** <https://daknoblo.github.io/AutoFileMover/>

> **Note on language:** the web interface is bilingual (German/English). Code,
> comments and this documentation are English.

## Screenshots

All screenshots are generated automatically from a demo instance, so they always
show the current interface — see [docs/demo.md](docs/demo.md) for every section.

[![Review queue](docs/images/review-queue.png)](docs/demo.md)

| Per-file decisions | Collisions |
| --- | --- |
| [![Per-file decisions](docs/images/review-files.png)](docs/demo.md) | [![Collision](docs/images/review-conflict.png)](docs/demo.md) |

## How it works

1. The media folder is mounted into the container (`/dataroot`). It contains the
   download folder as well as the target libraries.
2. A **watcher** (`fsnotify`) monitors the configured **source folders**. As soon
   as a download is "stable" (unchanged for a configurable period), it is
   processed.
3. The **scanner** reads the root folder (or the single file) including all files
   it contains.
4. This information is passed, together with the available libraries (and for
   series the existing series folders), to an **OpenAI-compatible AI endpoint**
   (e.g. **Azure AI Foundry / Azure OpenAI**). The AI returns the type, the target
   library, optionally a series folder, and a **confidence** (0–1).
5. If the confidence is **above the configured threshold** (default 90 %), a
   target resolves unambiguously, every file to be deleted reaches the threshold
   **on its own** and no video is left undecided, the item is **moved
   automatically**.
6. Otherwise (too uncertain, no matching series folder, AI unreachable) the item
   ends up in the **review queue**, where it can be confirmed or rejected
   manually in the UI.

### Manual target & error cases

If the AI does not return a usable assessment (endpoint error, 0 % confidence or
no resolvable target), the review card automatically shows the manual **target
selection** (library plus optional series folder). Cards with an already resolved
target additionally offer "choose target manually" to override it. If the desired
target folder does not exist yet, the same selection lets you **create a new
folder** (enter a name → "create folder"; it is created directly below the
library and set as the target). Choosing or creating a target is itself the
decision to move: every affected file switches to **move** automatically, so the
plan can be executed right away — only files explicitly marked `delete` keep that
action. Setting or creating a target by hand also clears the error and puts the
item back into normal review.

Picking a target and toggling a per-file action are stored immediately and never
wait for the media storage, so they stay instant while a share is saturated. The
check whether the destination already holds a colliding file needs to read that
folder and is therefore queued: the conflict box appears a moment after the
choice. Applying the plan re-checks the destination itself, so nothing is moved
past an unreviewed collision.

A **failed** AI call is **not** retried automatically on the next scan — the
endpoint is therefore not queried endlessly. A new attempt only happens
explicitly via "AI match".

### Keeping source listings current

Scans and background list refreshes reconcile stored entries with a fresh
filesystem read, without making extra AI calls or moving files. Missing review/error entries and
their queued jobs are removed, including when the source folder is completely
empty. Existing folders get an updated file list: unchanged files keep their
review decisions, while new or size-changed files require review. Completed
file actions remain recorded so interrupted transfers can still resume.
Unclaimed per-file jobs for missing or changed files are discarded. Items
currently being processed are reconciled on a subsequent refresh.

An unreadable or unavailable source is not treated as empty. Refresh failures
are shown in the UI and logged; no missing-entry cleanup is performed for that
source. List requests return the last saved state immediately and schedule a
shared background refresh, at most once every ten seconds after completion.
A slow refresh runs to completion without a five-second HTTP deadline, and
concurrent polls never start additional refresh tasks. The UI marks the lists
as potentially stale while a refresh runs or has failed, and reloads them when
it finishes. Completed history without outstanding jobs does not require
per-item filesystem reads.

Completed, rejected and skipped items remain in **History**. **Clear history**
removes these database records and their jobs after confirmation, but never
files on disk or items with pending/running jobs. Sources still on disk can be
detected again after their history record is cleared.

### Assignment rules

Per library, the **"use a subfolder per title"** checkbox controls how items are
filed (switchable in the settings at any time; default: off for movies, on for
series and documentaries):

- **Subfolder off** (typical for movies) → the item lands directly in the
  library's root folder.
- **Subfolder on** (typical for series/documentaries) → the item is only filed
  into an **already existing subfolder**. If the AI finds no matching one, the
  item goes to the review queue, where the folder can be selected or created
  manually.
- Files are **moved**; across different file systems this automatically falls
  back to copy + delete (cross-device fallback).

### Per-file decision

A source folder often contains several files (movie, sample, NFO …). The AI
evaluates **each file individually** and proposes an action with a confidence:

- `move` – the wanted media (feature, every episode or movie part, subtitles)
  → to the target.
- `delete` – sample clips, `.nfo`, screenshots, checksums → deleted permanently.
- `keep` – uncertain → stays for manual review.

Each file shows what happens to it: a destination folder for a move, an explicit
**deleted** marker for a delete, and a review note otherwise — so a completed
delete can never be mistaken for a file that was left behind.

A wrongly deleted **video** cannot be recovered, so the service only plans a
video for deletion when it is unambiguously a sample or trailer. All of these
must hold, otherwise the file goes to manual review, whatever the model says:

- it sits in a `Sample`/`Trailer` folder, its name ends in `sample`, `trailer` or
  `teaser`, or starts with `sample-`;
- it is smaller than 1 GiB;
- next to other videos it is at most a quarter of the largest one (a sample that
  names an episode: of that same episode); on its own it carries no episode or
  part number.

An item with a video awaiting that decision is never processed automatically. An
explicit per-file choice you make yourself is never overridden.

The review queue shows the folder with all files, action labels and percentages.
On a confident auto-move the movie is moved, leftovers are deleted and the empty
source folder is removed; in what-if mode everything can be controlled per file
beforehand.

### Background queue

File operations never block the interface. Every action that touches the storage
— "execute plan", a single move/delete, creating a folder, an AI re-check — is
handed to a background queue and confirmed immediately, so all buttons stay
usable even while the underlying share is saturated.

The **Queue** tab lists every job with its state, attempt count, next retry and
error message, and lets you retry or cancel one. A badge in the header shows how
much work is still outstanding.

**Clean up queue**, next to the Queue heading, removes completed and failed
jobs as well as orphaned jobs without an item record after confirmation.
Valid pending jobs and all running jobs are retained. Cleanup never deletes
media files or history records, and it requests a fresh background source
check to discard work for missing source entries. It remains responsive even
if storage is unavailable; source-check failures are shown separately.

Once an action is queued, that card's buttons are **locked** until the worker is
done with it, so the queue stays the single source of truth for what is still
outstanding and a second click cannot pile up duplicate work. The card badge
shows whether the job is waiting, running or failed; a **failed** job leaves the
buttons usable, because that one needs a new decision rather than more waiting.
The destination check that runs after every plan change is background
housekeeping and never locks a card.

If the media root becomes unwritable (share offline, no free IOPS), the queue
**pauses** instead of failing: jobs are kept, no retry budget is consumed, and
processing resumes automatically once storage responds again. Transient I/O
errors are retried with an exponential backoff; errors that can never succeed
(missing file, no target selected) are marked failed and wait for you.

Because each completed file is persisted immediately, restarting the container
mid-transfer resumes the plan where it stopped rather than redoing it.

### Collisions with existing files

Before a file is moved, the service checks the target directory for an
**existing** file — either with an identical name or, for videos only, a video of
the same episode (`SxxExx`) under a different release name. Subtitles and other
files only collide on an identical name and can never replace a video. If a
collision is found, the item goes to the review queue automatically (no
auto-move, no overwriting).

There, a **side-by-side comparison** shows both candidates: file name, size and
the quality attributes derived from the release name (resolution, codec, HDR/DV,
source — entirely without `ffprobe`, so the image stays small). You decide per
conflict:

- **Take the new one (replace)** – the new file is first brought completely into
  the target folder; only then is the existing file replaced or deleted. A failed
  or interrupted transfer keeps the existing file.
- **Keep the existing one** – the existing file stays and the new (duplicate) one
  is removed from the source folder.

As long as a conflict is unresolved, "execute plan" stays disabled.

### Language & About

The interface is bilingual (German/English, switch in the header). The **About**
tab shows version, commit, build date and Go version; header and footer link to
the repository.

## Quick start (Docker Compose)

Adjust `docker-compose.yml` (especially the media volume) and start it:

```bash
docker compose up -d
```

Then open the web UI: <http://localhost:8080>

In the UI:

1. Add a **source folder**, e.g. `/dataroot/Downloads`.
2. Add **libraries**, e.g.
   - `Movies` (movie) → `/dataroot/Movies`
   - `Series` (series) → `/dataroot/Series`
   - `Docs` (documentary) → `/dataroot/Documentaries`
3. Under **settings**, configure the AI endpoint and set the threshold as well as
   "automatic moving".

> All paths entered in the UI must live **inside** `AFM_MEDIA_ROOT` and must
> exist.

## Configuring the AI endpoint (Azure AI Foundry / Azure OpenAI)

AutoFileMover reaches its model in one of two ways. **Foundry mode** discovers
the endpoint and the usable deployments from Azure, **manual mode** takes them
from the settings page. Both are configured in the **Settings** tab, where a
**Test connection** button verifies the stored configuration against the live
endpoint and reports the reason when it fails.

### Foundry mode (discovered from Azure)

Set the four identity variables below and AutoFileMover resolves the OpenAI v1
endpoints itself and offers every chat-capable deployment in a dropdown;
**Reload deployments** refreshes that list. There is no endpoint, API version
or API key to enter, because requests are signed with a short-lived Entra token
instead of a stored key.

`AZURE_RESOURCE_ID` is the **anchor**. Besides that account, AutoFileMover lists
the other **OpenAI and AI Services** accounts of the same resource group (ARM
"Accounts – List By Resource Group") and reads the deployments of each one, so
a model deployed later in another account or region needs no reconfiguration.
Accounts of other kinds (for example Document Intelligence) are ignored. Each
account has its own endpoint, and **a request always goes to the endpoint of the
account that holds the selected deployment**, never to the anchor by default.
A deployment name is only unique together with its account, so the selection
stores both and the dropdown shows the account, e.g.
`gpt-6.3-astra · ddf6-foundry-pl`. A selection saved before accounts were tracked
is attributed to the anchor account, or to the only account that has a
deployment of that name.

Required roles for the service principal:

| Role                               | Scope                          | Purpose                                    |
| ---------------------------------- | ------------------------------ | ------------------------------------------ |
| **Reader**                         | the **resource group**         | list the accounts and their deployments    |
| **Cognitive Services OpenAI User** | **each account** that is used  | run inference                              |

Without Reader on the resource group the anchor account (and anything
discovered earlier) stays usable and the settings page shows a warning. If a
single account cannot be read, the other accounts are unaffected and that
account keeps its last known deployments. Discovery uses at most four parallel
requests, time limits and retries for throttling and server errors, and follows
pagination links only within the same ARM path, so the token never leaves the
ARM host.

Only deployments that Azure reports as provisioned and
chat-capable appear; embedding, image, audio, batch and responses-only
deployments are filtered out. Models that accept no custom temperature, such as
the GPT-5.x, GPT-6.x Astra and o-series families, are recognised from the deployment metadata, so
no request is wasted discovering the rejection.

The discovered list is a convenience, not an authority: it is cached for a few
minutes, so a deployment it does not currently mention is still saved and used,
and only the endpoint decides whether a call succeeds. A selection that the
latest discovery no longer lists is marked in the dropdown.

### Manual mode (typed in)

With none of the Azure identity variables set, the settings page keeps the
classic fields:

| Field              | Example                                    |
| ------------------ | ------------------------------------------ |
| Base URL           | `https://<resource>.openai.azure.com`      |
| Deployment/model   | `gpt-4o-mini` (the name of your deployment)|
| Azure API version  | `2024-06-01`                               |
| API key            | your Azure key                             |

The base URL decides which request shape is used:

- `https://<resource>.openai.azure.com` **plus an API version** uses the classic
  Azure path `/openai/deployments/<model>/chat/completions?api-version=...`.
- `https://<resource>.services.ai.azure.com/openai/v1` (Azure AI Foundry, the
  OpenAI-compatible v1 API) uses `<base>/chat/completions` with the deployment
  name in the request body. **Leave the API version empty** — a value in that
  field is ignored for v1 endpoints instead of producing an invalid URL.
- `https://api.openai.com/v1` (or any compatible proxy) uses
  `<base>/chat/completions`. A URL that already ends in `/chat/completions` is
  used unchanged.

Requests to `*.azure.com` are authenticated with the `api-key` header, all
others with a bearer token. Reasoning models such as the GPT-5.x and GPT-6.x
Astra families only accept their default temperature; known model names are sent
without it from the start, and for any other name AutoFileMover detects the
rejection once and omits the parameter for that model from then on.

The API key is stored in the database and only shown as "set" in the UI, never
returned. The endpoint is user-configurable, so redirects are refused — the
credential never follows a redirect to another host — and an upstream error is
shortened and stripped of control characters before it is shown.

## Configuration (environment variables)

| Variable                | Default                       | Description                                          |
| ----------------------- | ----------------------------- | ---------------------------------------------------- |
| `AFM_HTTP_ADDR`         | `:8080`                       | Listen address of the web server                     |
| `AFM_DB_PATH`           | `/appdata/autofilemover.db`   | Path of the SQLite database                          |
| `AFM_MEDIA_ROOT`        | `/dataroot`                   | Root of the mounted media directory                  |
| `AFM_STABILITY_WINDOW`  | `30s`                         | Quiet period before a download is processed          |
| `AFM_SCAN_INTERVAL`     | `5m`                          | Fallback interval for periodic scans                 |
| `AFM_LOG_LEVEL`         | `info`                        | `debug`, `info`, `warn`, `error`                     |

### Azure AI Foundry identity (optional)

Setting any of these switches the AI endpoint into Foundry mode. Each variable
is also accepted with the project prefix (`AFM_AZURE_RESOURCE_ID` and so on),
which takes precedence over the conventional Azure spelling.

| Variable               | Description                                                                                                                  |
| ---------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `AZURE_RESOURCE_ID`    | Account resource ID: `/subscriptions/<id>/resourceGroups/<group>/providers/Microsoft.CognitiveServices/accounts/<account>`    |
| `AZURE_TENANT_ID`      | Entra tenant ID (UUID)                                                                                                        |
| `AZURE_CLIENT_ID`      | Application/client ID of the service principal (UUID)                                                                         |
| `AZURE_CLIENT_SECRET`  | **Secret.** Client secret, supplied through the environment only — it is never written to the database or returned by the API |

Use the **account** resource ID, not a Foundry project URL; it only anchors the
discovery, the other accounts of its resource group are found automatically
(no further variable is needed). An incomplete
identity still enables Foundry mode and reports what is missing in the settings
page, rather than silently falling back to the manual fields.

Application settings (AI config, threshold, sources, libraries) are stored in the
database and managed through the UI.

## Local development (dev container)

The repository contains a dev container (`.devcontainer/devcontainer.json`) with
the Go toolchain. Open it in VS Code via "Reopen in Container", then:

```bash
mkdir -p devmedia/Downloads devmedia/Movies data
go run ./cmd/autofilemover
```

The UI is then reachable on port `8080`. The dev container sets `AFM_MEDIA_ROOT`
to `devmedia` and a short stability window.

### Build & tests

```bash
go build ./...
go vet ./...
go test ./...
```

## Documentation

The full documentation is published at
<https://daknoblo.github.io/AutoFileMover/>.

- [docs/demo.md](docs/demo.md) — screenshots of every section
- [docs/installation.md](docs/installation.md)
- [docs/configuration.md](docs/configuration.md)
- [docs/architecture.md](docs/architecture.md)
- [docs/development.md](docs/development.md)

## Security

- No built-in authentication — run it behind a reverse proxy or VPN.
- The API key is stored in the database and never returned to the UI. The Azure
  client secret is read from the environment only and is never persisted.
- The AI endpoint is user-configurable, so its credential never follows a
  redirect, and Azure discovery only trusts an endpoint that belongs to an
  account of the configured resource group; the Entra token is only ever signed
  for the endpoints verified by the last discovery.
- Paths are validated against `AFM_MEDIA_ROOT`; file actions only apply to
  already scanned files. Deletion is permanent (use what-if first).
- The container runs as a non-root distroless image with its own healthcheck.

## Container image (GitHub Actions)

`.github/workflows/ci.yml` checks vet, lint, tests and static builds.
`.github/workflows/release.yml` builds and publishes the container image to
**GHCR** (`ghcr.io/<owner>/<repo>`) for `linux/amd64` and `linux/arm64`,
generates SBOM and provenance, signs keyless with cosign and uploads the Trivy
scan as SARIF.
`.github/workflows/docs.yml` regenerates the screenshots and the demo page and
deploys the documentation site to GitHub Pages.

- `main`: tags `latest` and `stable` (newest `main` build)
- `develop`: tag `dev`
- Releases: via git tag `vX.Y.Z` (fixed `X.Y.Z` and `X.Y` tags; they never move `latest`)

## Project structure

```
cmd/autofilemover/    # main, wiring & graceful shutdown
cmd/afm-demo/         # seeded demo instance (screenshots, playground)
internal/config/      # env configuration
internal/store/       # SQLite (settings, sources, libraries, items)
internal/ai/          # OpenAI/Azure compatible client + classifier
internal/foundry/     # Azure AI Foundry deployment discovery (Entra identity)
internal/scanner/     # download detection & file reading
internal/mover/       # moving with cross-device fallback
internal/engine/      # orchestration: scan → classify → decide → move/queue
internal/watcher/     # fsnotify monitoring + periodic scan
internal/web/         # REST API + embedded web UI (DE/EN)
internal/demo/        # sample data for the demo instance
internal/version/     # build metadata (ldflags)
tools/screenshots/    # Playwright capture -> docs/images + docs/demo.md
tools/site/           # static site generator for GitHub Pages
```

## Notes on permissions

Moved files belong to the user the container runs as. For correct Jellyfin
permissions, set `user: "PUID:PGID"` in `docker-compose.yml` to match your media
folder.

## License

Released under the [MIT License](LICENSE).
