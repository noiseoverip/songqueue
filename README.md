# SongQueue

A small web app for running a song queue: upload mp3s into a project, order them by
dragging, trim/fade/boost each one, and play them one after another.

**[Docs with screenshots](https://noiseoverip.github.io/songqueue/)** (source: [docs/index.html](docs/index.html))

![A project playing its first song](docs/img/playing.png)

Go + htmx + daisyUI (Tailwind) + a bit of plain JavaScript. See [requirements.md](requirements.md).

## Features

- **Projects** – each has its own URL, `/p/<project-id>` (id derived from the name).
- **Upload** mp3 files (drop or pick, several at once). Files are validated server side
  (MPEG audio frames must be present) and stored in Google Cloud Storage.
- **Queue** – drag the `⠿` handle to reorder. Playback is controlled only from the bar at
  the bottom: *Play* starts the cued song (outlined, ▶), *Stop* fades it out over the stop
  ease out (a ring fills around the button meanwhile; click Stop again to cancel and keep
  playing) and cues the next one, *Next* cues the following song and is disabled while a
  song plays, so Stop is the only way to end one (Space = Play / Stop). Click a song to cue it; while a song plays,
  clicks on the list do nothing, so a stray tap can't interrupt it – scrolling, reordering
  and the song menu still work. The playing song shows an equalizer and progress; click or
  drag either progress bar to jump forward or back within the song's trimmed range.
- **Song menu** (`⋮` or right click): *Edit / rename…*, *Duplicate* (a new queue entry that
  references the same mp3 – nothing is copied), *Delete* (the mp3 is removed once no entry
  references it).
- **Per-song settings**: display name, start / end (drag the handles on the bar),
  ease in, ease out, volume 0–200%. The bar draws the resulting volume envelope, and
  *Preview start* / *Preview ending* play it before saving.
- **Project settings**: rename, auto play next song, *stop ease out* (seconds: clicking
  Stop fades the song out over it; a song that ends by itself uses only its own ease in /
  out), copy link, delete project.
- **Phones**: a floating volume slider over the list sets this device's volume (kept
  between visits). The screen stays on while a song plays, because iOS mutes web audio
  once the phone locks, so locking it by hand stops the music.
- **Client-side cache**: every song of an open project is downloaded into the browser's
  Cache Storage and reused for 7 days (the "offline" badge shows which are cached), so
  playback keeps working if the network drops. Song responses also carry
  `Cache-Control: max-age=604800, immutable`.
- **Basic auth** for every request; users come from an env var. No registration.
- Space bar = the Play / Stop button; the media pause key starts the same Stop fade.

## Configuration

| Variable        | Description                                                                 |
|-----------------|-----------------------------------------------------------------------------|
| `AUTH_USERS`    | **Required.** `USER:PASSWORD,USER:PASSWORD`                                 |
| `GCS_BUCKET`    | GCS bucket for project data and mp3s. If empty, `DATA_DIR` is used (dev only) |
| `GCS_PREFIX`    | Optional object name prefix inside the bucket                               |
| `DATA_DIR`      | Local storage dir when `GCS_BUCKET` is empty (default `./data`)             |
| `PORT`          | Listen port (default `8080`)                                                |
| `MAX_UPLOAD_MB` | Max size of one upload request (default `100`)                             |
| `MODE`          | `test` turns authentication off for local testing (see below)               |

GCS credentials come from Application Default Credentials
(`gcloud auth application-default login` locally, the service account on Cloud Run).
The service account needs `roles/storage.objectUser` on the bucket.

Storage layout:

```
projects/<id>/project.json        queue, settings, file metadata
projects/<id>/files/<fileId>.mp3  uploaded songs
```

## Common tasks

Uses [Task](https://taskfile.dev) (`brew install go-task`). Settings are read from `.env`
(`cp .env.example .env`); variables exported in your shell take precedence.

| Command             | What it does                                                         |
|---------------------|----------------------------------------------------------------------|
| `task run`          | Build and start a local instance (demo user from `.env.example` if no `.env`) |
| `task dev`          | Same, via `go run .`                                                 |
| `task build`        | Build `bin/songqueue` (skipped when nothing changed)                 |
| `task test` / `vet` / `fmt` / `tidy` | The usual Go tooling                                |
| `task check`        | gofmt check + vet + tests                                            |
| `task docker:run`   | Build the image and run it with `.env`                               |
| `task deploy`       | Deploy to Cloud Run (`REGION=... task deploy` to change region; asks first) |
| `task clean` / `clean:data` | Remove `bin/` / the local data directory (asks first)       |

Then open http://localhost:8080 and log in with one of the `AUTH_USERS`.

For local testing put `MODE=test` in `.env`: authentication is off and every request is
user `test`. The server then listens on localhost only, and refuses to start on Cloud Run
(the deploy never sets `MODE`, and `.env` is not part of the image).

Without Task:

```bash
set -a; . ./.env; set +a; go run .
```

## Deploy (Cloud Run)

Live setup (project `mysideprojects-171700`, region `us-east4`):

| Piece            | Name                                                              |
|------------------|-------------------------------------------------------------------|
| Cloud Run service | `songqueue` (max 1 instance, public URL, app does basic auth)    |
| Bucket           | `gs://mysideprojects-171700-songqueue` (private, uniform access)  |
| Service account  | `songqueue-run@mysideprojects-171700.iam.gserviceaccount.com`, with `roles/storage.objectUser` on the bucket only |
| Secret           | `songqueue-auth-users` → `AUTH_USERS` (the SA has `secretAccessor` on it) |

```bash
task deploy      # build from source and roll out
task auth:set    # change logins (prompts, hidden input), then rolls out a new revision
task logs        # latest logs
task url         # service URL
```

`task deploy` runs:

```bash
gcloud run deploy songqueue --source=. --region=us-east4 --project=mysideprojects-171700 \
  --service-account=songqueue-run@mysideprojects-171700.iam.gserviceaccount.com \
  --max-instances=1 --allow-unauthenticated \
  --set-env-vars=GCS_BUCKET=mysideprojects-171700-songqueue,MAX_UPLOAD_MB=30 \
  --set-secrets=AUTH_USERS=songqueue-auth-users:latest
```

`--allow-unauthenticated` only opens Cloud Run's front door; the app itself requires
basic auth. Cloud Run limits a request to 32 MiB, so the page uploads one file per
request and each mp3 can be up to 30 MB.

## Notes / limitations

- Project changes are serialized with an in-process lock: run **one instance**
  (`--max-instances 1`).
- Basic auth sends the password with every request: serve it over HTTPS.
- daisyUI, Tailwind (browser build), htmx and SortableJS are loaded from jsDelivr.
- Fades and >100% volume use the Web Audio API; loud settings above 100% can clip.
