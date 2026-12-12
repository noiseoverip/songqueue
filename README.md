# SongQueue

A small web app for running a song queue: upload mp3s into a project, order them by
dragging, trim/fade/boost each one, and play them one after another.

Go + htmx + daisyUI (Tailwind) + a bit of plain JavaScript. See [requirements.md](requirements.md).

## Features

- **Projects** – each has its own URL, `/p/<project-id>` (id derived from the name).
- **Upload** mp3 files (drop or pick, several at once). Files are validated server side
  (MPEG audio frames must be present) and stored in Google Cloud Storage.
- **Queue** – drag the `⠿` handle to reorder. Click a song to start/stop it; the playing
  song shows an equalizer and progress, and a bar at the bottom has Stop / Next.
- **Song menu** (`⋮` or right click): *Edit / rename…*, *Duplicate* (a new queue entry that
  references the same mp3 – nothing is copied), *Delete* (the mp3 is removed once no entry
  references it).
- **Per-song settings**: display name, start / end (drag the handles on the bar),
  ease in, ease out, volume 0–200%. The bar draws the resulting volume envelope, and
  *Preview start* / *Preview ending* play it before saving.
- **Project settings**: rename, auto play next song, copy link, delete project.
- **Client-side cache**: every song of an open project is downloaded into the browser's
  Cache Storage and reused for 7 days (the "offline" badge shows which are cached), so
  playback keeps working if the network drops. Song responses also carry
  `Cache-Control: max-age=604800, immutable`.
- **Basic auth** for every request; users come from an env var. No registration.
- Space bar stops the current song; media keys (pause / next) work too.

## Configuration

| Variable        | Description                                                                 |
|-----------------|-----------------------------------------------------------------------------|
| `AUTH_USERS`    | **Required.** `USER:PASSWORD,USER:PASSWORD`                                 |
| `GCS_BUCKET`    | GCS bucket for project data and mp3s. If empty, `DATA_DIR` is used (dev only) |
| `GCS_PREFIX`    | Optional object name prefix inside the bucket                               |
| `DATA_DIR`      | Local storage dir when `GCS_BUCKET` is empty (default `./data`)             |
| `PORT`          | Listen port (default `8080`)                                                |
| `MAX_UPLOAD_MB` | Max size of one upload request (default `100`)                             |

GCS credentials come from Application Default Credentials
(`gcloud auth application-default login` locally, the service account on Cloud Run).
The service account needs `roles/storage.objectAdmin` on the bucket.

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

Without Task:

```bash
set -a; . ./.env; set +a; go run .
```

## Deploy (Cloud Run)

`task deploy` runs roughly:

```bash
gcloud run deploy songqueue --source . --region europe-west1 \
  --max-instances 1 --allow-unauthenticated \
  --set-env-vars "^@^GCS_BUCKET=my-bucket@AUTH_USERS=alice:secret,bob:secret2"
```

`--allow-unauthenticated` only opens it to Cloud Run's front door; the app itself still
requires basic auth. Prefer a Secret Manager secret for `AUTH_USERS`.
Cloud Run limits request bodies to 32 MiB, so `task deploy` defaults `MAX_UPLOAD_MB` to 30.

## Notes / limitations

- Project changes are serialized with an in-process lock: run **one instance**
  (`--max-instances 1`).
- Basic auth sends the password with every request: serve it over HTTPS.
- daisyUI, Tailwind (browser build), htmx and SortableJS are loaded from jsDelivr.
- Fades and >100% volume use the Web Audio API; loud settings above 100% can clip.
